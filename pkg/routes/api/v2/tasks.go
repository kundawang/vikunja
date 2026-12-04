// Vikunja is a to-do list application to facilitate your life.
// Copyright 2018-present Vikunja and contributors. All rights reserved.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package apiv2

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/events"
	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/modules/humabridge"
	"code.vikunja.io/api/pkg/web"
	"code.vikunja.io/api/pkg/web/handler"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/conditional"
)

// expandDoc lists the accepted expand values; shared between the by-id and
// by-index operations so the docs stay in sync.
const expandDoc = "Embed extra, more expensive data in each task. Repeatable. One of: subtasks, buckets, reactions, comments, comment_count, time_entries_count, is_unread. Expanding can return more tasks than the page limit (subtasks) and inflate the response."

// parseTaskExpand turns the raw `expand` query values into validated
// TaskCollectionExpandable entries. Kept package-level for the TaskCollection
// list endpoint, which accepts the same option. An invalid value returns the
// model's own validation error, which translateDomainError maps to 422.
func parseTaskExpand(raw []string) ([]models.TaskCollectionExpandable, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	expand := make([]models.TaskCollectionExpandable, 0, len(raw))
	for _, e := range raw {
		v := models.TaskCollectionExpandable(e)
		if err := v.Validate(); err != nil {
			return nil, err
		}
		expand = append(expand, v)
	}
	return expand, nil
}

// RegisterTaskRoutes wires Task CRUD onto the Huma API. The list lives on
// TaskCollection, not here.
func RegisterTaskRoutes(api huma.API) {
	tags := []string{"tasks"}

	Register(api, huma.Operation{
		OperationID: "tasks-read",
		Summary:     "Get a task",
		Description: "Returns a single task by its numeric id. Sends an ETag; pass it as If-None-Match on a later read to get a 304 Not Modified. " + expandDoc,
		Method:      "GET",
		Path:        "/tasks/{task}",
		Tags:        tags,
	}, tasksRead)

	Register(api, huma.Operation{
		OperationID: "tasks-read-by-index",
		Summary:     "Get a task by its project index",
		Description: "Returns a single task addressed by its per-project index. Historical addresses redirect. The {project} segment accepts either a numeric project id or a textual project identifier (e.g. \"PROJ\"); a value made solely of digits is always treated as an id. " + expandDoc,
		Method:      "GET",
		Path:        "/projects/{project}/tasks/by-index/{index}",
		Tags:        tags,
		Responses: map[string]*huma.Response{
			"default": defaultErrorResponse(api),
			"307": {
				Description: "Historical address; Location holds the task's current one.",
				Headers: map[string]*huma.Param{
					"Location": {
						Description: "Current v2 by-index address, query string preserved.",
						Schema:      &huma.Schema{Type: huma.TypeString, Format: "uri-reference"},
					},
					"Cache-Control": {
						Description: "no-store",
						Schema:      &huma.Schema{Type: huma.TypeString},
					},
				},
			},
		},
	}, tasksReadByIndex)

	Register(api, huma.Operation{
		OperationID: "tasks-create",
		Summary:     "Create a task",
		Description: "Creates a task in the project from the URL. The authenticated user needs write access to that project and becomes the task's creator. " +
			"Pass an `Idempotency-Key` header (up to 255 characters) to make the create project-scoped and persistent: the same key with the same request content returns the already-created task (HTTP 200 with `Idempotency-Replayed: true`), so network retries, two concurrent clients and a server restart never produce a duplicate. Reusing the same key with different content returns 409 Conflict with numeric error code 4043 and `details.existing_task_id`. Without the header the endpoint behaves as before and every call creates a task.",
		Method: "POST",
		Path:   "/projects/{project}/tasks",
		Tags:   tags,
	}, tasksCreate)

	Register(api, huma.Operation{
		OperationID: "tasks-update",
		Summary:     "Update a task",
		Description: "Replaces all of a task's fields; requires write access. Setting project_id to a different project moves the task and also requires write access to the target project. Use PATCH for a partial update.",
		Method:      "PUT",
		Path:        "/tasks/{task}",
		Tags:        tags,
	}, tasksUpdate)

	Register(api, huma.Operation{
		OperationID: "tasks-delete",
		Summary:     "Delete a task",
		Description: "Moves a task to the trash. Requires write access to its project. Trashed tasks can be restored for 30 days before they are deleted permanently.",
		Method:      "DELETE",
		Path:        "/tasks/{task}",
		Tags:        tags,
	}, tasksDelete)
}

func init() { AddRouteRegistrar(RegisterTaskRoutes) }

type taskReadOneBody struct {
	models.Task
	MaxPermission models.Permission `json:"max_permission" readOnly:"true" doc:"The maximum permission the requesting user has on this task (0=read, 1=read/write, 2=admin)."`
}

func tasksRead(ctx context.Context, in *struct {
	ID     int64    `path:"task" doc:"The numeric id of the task."`
	Expand []string `query:"expand,explode" enum:"subtasks,buckets,reactions,comments,comment_count,time_entries_count,is_unread" doc:"Embed extra data per task. Repeatable."`
	Format string   `query:"format" enum:"html,markdown" doc:"How rich-text fields are exchanged. See the API description."`
	conditional.Params
}) (*singleReadBody[taskReadOneBody], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	expand, err := parseTaskExpand(in.Expand)
	if err != nil {
		return nil, translateDomainError(err)
	}
	task := &models.Task{ID: in.ID, Expand: expand}
	maxPermission, err := handler.DoReadOne(ctx, task, a)
	if err != nil {
		return nil, translateDomainError(err)
	}
	body := &taskReadOneBody{Task: *task, MaxPermission: models.Permission(maxPermission)}
	convertTasksToMarkdown(ctx, &body.Task)
	return conditionalReadResponse(&in.Params, body, task.Updated, maxPermission)
}

type taskReadByIndexResponse struct {
	Status       int
	ETag         string  `header:"ETag"`
	Location     *string `header:"Location" hidden:"true"`
	CacheControl *string `header:"Cache-Control" hidden:"true"`
	Body         *taskReadOneBody
}

func tasksReadByIndex(ctx context.Context, in *struct {
	Project string   `path:"project" doc:"A numeric project id or a textual project identifier (e.g. \"PROJ\")."`
	Index   int64    `path:"index" doc:"The per-project task index."`
	Expand  []string `query:"expand,explode" enum:"subtasks,buckets,reactions,comments,comment_count,time_entries_count,is_unread" doc:"Embed extra data per task. Repeatable."`
	Format  string   `query:"format" enum:"html,markdown" doc:"How rich-text fields are exchanged. See the API description."`
	conditional.Params
}) (*taskReadByIndexResponse, error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	expand, err := parseTaskExpand(in.Expand)
	if err != nil {
		return nil, translateDomainError(err)
	}
	projectID, err := resolveProjectIdentifier(a, in.Project)
	if err != nil {
		return nil, err
	}

	task := &models.Task{ProjectID: projectID, Index: in.Index, Expand: expand}
	maxPermission, err := handler.DoReadOne(ctx, task, a)
	if err == nil {
		body := &taskReadOneBody{Task: *task, MaxPermission: models.Permission(maxPermission)}
		convertTasksToMarkdown(ctx, &body.Task)
		response, err := conditionalReadResponse(&in.Params, body, task.Updated, maxPermission)
		if err != nil {
			return nil, err
		}
		return &taskReadByIndexResponse{
			Status: http.StatusOK,
			ETag:   response.ETag,
			Body:   response.Body,
		}, nil
	}
	if !models.IsErrTaskDoesNotExist(err) {
		return nil, translateDomainError(err)
	}

	s := db.NewSession()
	defer s.Close()

	// Otherwise 307/403 vs 404 lets callers probe retired indexes of projects they cannot read.
	canReadProject, _, err := (&models.Project{ID: projectID}).CanRead(s, a)
	if err != nil {
		return nil, translateDomainError(err)
	}
	if !canReadProject {
		return nil, errReadForbidden(a)
	}

	taskID, err := models.GetTaskIDByIndexAlias(s, projectID, in.Index)
	if err != nil {
		return nil, translateDomainError(err)
	}

	task = &models.Task{ID: taskID}
	canRead, _, err := task.CanRead(s, a)
	if err != nil {
		return nil, translateDomainError(err)
	}
	if !canRead {
		return nil, errReadForbidden(a)
	}

	location := &url.URL{
		Path: GroupPrefix + "/projects/" + strconv.FormatInt(task.ProjectID, 10) +
			"/tasks/by-index/" + strconv.FormatInt(task.Index, 10),
	}
	if ec := humabridge.EchoContextFrom(ctx); ec != nil {
		location.RawQuery = (*ec).Request().URL.RawQuery
	}
	locationValue := location.String()
	cacheControl := "no-store"
	return &taskReadByIndexResponse{
		Status:       http.StatusTemporaryRedirect,
		Location:     &locationValue,
		CacheControl: &cacheControl,
	}, nil
}

// tasksCreateIdempotencyMaxAttempts bounds the race/lock retry loop for a
// keyed create. The unique index resolves most races on the first retry; the
// extra passes absorb transient SQLite lock contention in tests and small
// deployments.
const tasksCreateIdempotencyMaxAttempts = 4

// tasksCreateInput is the POST /projects/{project}/tasks request. The
// Idempotency-Key header is optional; absent (or blank) means the legacy
// non-idempotent create path.
type tasksCreateInput struct {
	Project        int64  `path:"project" doc:"The numeric id of the project to create the task in."`
	Format         string `query:"format" enum:"html,markdown" doc:"How rich-text fields are exchanged. See the API description."`
	IdempotencyKey string `header:"Idempotency-Key" maxLength:"255" doc:"A client-generated key that makes this create idempotent within the project. Same key plus same content replays the original task; same key with different content yields 409 (code 4043). Persisted server-side, so retries and restarts deduplicate."`
	Body           models.Task
}

// tasksCreateOutput is the create response. Status is set explicitly: 201 for
// a newly created task and 200 for an idempotent replay. The
// Idempotency-Replayed header marks the replay. Body stays the bare Task, so
// the wire shape is identical to the non-idempotent create.
type tasksCreateOutput struct {
	Status              int     `json:"-"`
	IdempotencyReplayed *string `header:"Idempotency-Replayed" doc:"Set to \"true\" when the response replays a task created earlier under the same Idempotency-Key instead of creating a new one."`
	Body                *models.Task
}

func tasksCreate(ctx context.Context, in *tasksCreateInput) (*tasksCreateOutput, error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	task := &in.Body
	task.ProjectID = in.Project // URL wins over body
	if err := convertToHTML(ctx, &task.Description); err != nil {
		return nil, translateDomainError(err)
	}

	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return tasksCreatePlain(ctx, task, a)
	}

	contentHash := models.HashTaskCreateContent(task)

	// Concurrent clients sharing a key race on the composite unique index.
	// The claim row is inserted before the task in the same transaction, so
	// the loser fails at the claim insert, rolls back (nothing else was
	// written), and retries with a fresh transaction; the retry reads the
	// winner's committed key row and replays or conflicts.
	var outcome *models.TaskIdempotentCreateOutcome
	for attempt := 0; attempt < tasksCreateIdempotencyMaxAttempts; attempt++ {
		s := db.NewSession()

		canCreate, err := task.CanCreate(s, a)
		if err != nil {
			_ = s.Rollback()
			events.CleanupPending(s)
			_ = s.Close()
			return nil, translateDomainError(err)
		}
		if !canCreate {
			_ = s.Rollback()
			events.CleanupPending(s)
			_ = s.Close()
			log.Warningf("Tried to create while not having the permissions for it (User: %v)", a.GetID())
			return nil, translateDomainError(handler.ErrGenericForbidden{})
		}

		outcome, err = models.CreateTaskWithIdempotencyKey(s, task, a, key, contentHash)
		if err == nil {
			if commitErr := s.Commit(); commitErr != nil {
				events.CleanupPending(s)
				_ = s.Close()
				if attempt+1 < tasksCreateIdempotencyMaxAttempts && isTransientCreateDBError(commitErr) {
					time.Sleep(tasksCreateRetryBackoff(attempt))
					continue
				}
				return nil, translateDomainError(commitErr)
			}
			events.DispatchPending(ctx, s)
			_ = s.Close()
			break
		}

		_ = s.Rollback()
		events.CleanupPending(s)
		_ = s.Close()

		var race *models.ErrTaskIdempotencyKeyRace
		if errors.As(err, &race) || isTransientCreateDBError(err) {
			if attempt+1 < tasksCreateIdempotencyMaxAttempts {
				time.Sleep(tasksCreateRetryBackoff(attempt))
				continue
			}
		}
		return nil, translateDomainError(err)
	}

	if outcome == nil {
		return nil, huma.Error500InternalServerError("could not create task with the provided idempotency key")
	}

	responseTask := outcome.Created
	replayed := outcome.Replayed
	if replayed {
		// Load the stored task through the read pipeline so the replay body
		// carries the same enriched shape (creator, identifier, …) as a
		// fresh create/read response. Permission was already proven on the
		// URL's project; DoReadOne re-checks via the task's project.
		loaded := &models.Task{ID: outcome.Key.TaskID}
		if _, err := handler.DoReadOne(ctx, loaded, a); err != nil {
			return nil, translateDomainError(err)
		}
		responseTask = loaded
	}

	if err := addPositionsToTasks(responseTask); err != nil {
		return nil, translateDomainError(err)
	}
	convertTasksToMarkdown(ctx, responseTask)

	out := &tasksCreateOutput{Body: responseTask}
	if replayed {
		replayHeader := "true"
		out.Status = http.StatusOK
		out.IdempotencyReplayed = &replayHeader
	} else {
		out.Status = http.StatusCreated
	}
	return out, nil
}

// tasksCreatePlain preserves the historical create behavior for requests
// without an Idempotency-Key: the generic DoCreate pipeline owns its
// transaction, events and permission check.
func tasksCreatePlain(ctx context.Context, task *models.Task, a web.Auth) (*tasksCreateOutput, error) {
	if err := handler.DoCreate(ctx, task, a); err != nil {
		return nil, translateDomainError(err)
	}
	if err := addPositionsToTasks(task); err != nil {
		return nil, translateDomainError(err)
	}
	convertTasksToMarkdown(ctx, task)
	return &tasksCreateOutput{Status: http.StatusCreated, Body: task}, nil
}

// tasksCreateRetryBackoff is a short linear backoff between race/lock retries.
func tasksCreateRetryBackoff(attempt int) time.Duration {
	return time.Duration(10*(attempt+1)) * time.Millisecond
}

// isTransientCreateDBError classifies lock contention and serialization
// failures worth retrying the whole keyed attempt for. Unique-constraint
// losses on the idempotency key are wrapped as ErrTaskIdempotencyKeyRace and
// handled by the same retry loop.
func isTransientCreateDBError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	markers := []string{
		"database is locked",       // SQLite SQLITE_BUSY
		"database table is locked", // SQLite shared-cache SQLITE_LOCKED
		"sqlite_busy",              // driver-level busy marker
		"sqlstate 40001",           // PostgreSQL serialization failure
		"sqlstate 40p01",           // PostgreSQL deadlock detected
		"deadlock detected",        // PostgreSQL / generic
		"error 1213",               // MySQL/MariaDB deadlock
		"error 1205",               // MySQL/MariaDB lock wait timeout
		"lock wait timeout exceeded",
	}
	for _, marker := range markers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func addPositionsToTasks(tasks ...*models.Task) error {
	s := db.NewSession()
	defer s.Close()
	return models.AddPositionsToTasks(s, tasks)
}

// Body matches the read shape so AutoPatch's GET→PUT echo of max_permission validates.
func tasksUpdate(ctx context.Context, in *struct {
	ID     int64  `path:"task"`
	Format string `query:"format" enum:"html,markdown" doc:"How rich-text fields are exchanged. See the API description."`
	Body   taskReadOneBody
}) (*singleBody[models.Task], error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	task := &in.Body.Task
	task.ID = in.ID // URL wins over body
	if err := convertToHTML(ctx, &task.Description); err != nil {
		return nil, translateDomainError(err)
	}
	if err := handler.DoUpdate(ctx, task, a); err != nil {
		return nil, translateDomainError(err)
	}
	convertTasksToMarkdown(ctx, task)
	return &singleBody[models.Task]{Body: task}, nil
}

func tasksDelete(ctx context.Context, in *struct {
	ID int64 `path:"task"`
}) (*emptyBody, error) {
	a, err := authFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	if err := handler.DoDelete(ctx, &models.Task{ID: in.ID}, a); err != nil {
		return nil, translateDomainError(err)
	}
	return &emptyBody{}, nil
}

// resolveProjectIdentifier turns the {project} path segment into a numeric
// project id. A pure-digit value is always an id (mirroring v1's
// ResolveProjectIdentifier middleware); anything else is looked up as a
// case-insensitive identifier among the projects a can read and 404s otherwise.
func resolveProjectIdentifier(a web.Auth, raw string) (int64, error) {
	if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return id, nil
	}
	s := db.NewSession()
	defer s.Close()
	project, err := models.GetProjectSimpleByIdentifier(s, a, raw)
	if err != nil {
		return 0, translateDomainError(err)
	}
	return project.ID, nil
}
