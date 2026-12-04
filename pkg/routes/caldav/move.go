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

package caldav

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/events"
	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/models"
	user2 "code.vikunja.io/api/pkg/user"

	"github.com/labstack/echo/v5"
	"xorm.io/xorm"
)

// caldav-go's method dispatch has no MOVE case and answers every MOVE with a
// blanket 501 (see handlers/builder.go), which makes CalDAV clients unable to
// drag a task from one project calendar to another (vikunja#4528). Like the
// PROPPATCH and sync-collection REPORT intercepts, MOVE is answered in-house
// here and performed through the same Task.Update path as the REST API, so the
// index aliases, kanban buckets/positions and every permission rule that
// govern a project change are applied exactly once.

var (
	errMoveMissingDestination = errors.New("MOVE request without Destination header")
	errMoveBadDestination     = errors.New("MOVE Destination does not identify a CalDAV project task")
)

// caldavMoveTarget is the parsed Destination of a MOVE request.
type caldavMoveTarget struct {
	// projectID is the numeric id of the destination project.
	projectID int64
	// uid is the resource segment of the destination href. Empty when the
	// Destination names a collection; the source UID is kept in that case.
	uid string
}

// parseMoveDestination parses the MOVE Destination header. RFC 4918 §9.9 allows
// it to be an absolute URI or an absolute path; only the path is relevant
// because the host is the client's own base URL and every CalDAV href lives
// under /dav/projects/<project>/<uid>.ics.
func parseMoveDestination(destination string) (*caldavMoveTarget, error) {
	destination = strings.TrimSpace(destination)
	if destination == "" {
		return nil, errMoveMissingDestination
	}

	escapedPath := destination
	if strings.HasPrefix(destination, "http://") || strings.HasPrefix(destination, "https://") {
		u, err := url.Parse(destination)
		if err != nil {
			return nil, errMoveBadDestination
		}
		escapedPath = u.EscapedPath()
	} else if i := strings.IndexAny(destination, "?#"); i >= 0 {
		// A relative reference must not carry query/fragment into the path.
		escapedPath = destination[:i]
	}

	segments := strings.Split(strings.Trim(escapedPath, "/"), "/")
	// /dav/projects/<project>[/<task>.ics]
	if len(segments) < 3 || segments[0] != DavBasePath[1:] || segments[1] != "projects" {
		return nil, errMoveBadDestination
	}

	projectID, err := strconv.ParseInt(segments[2], 10, 64)
	if err != nil || projectID < 1 {
		return nil, errMoveBadDestination
	}

	target := &caldavMoveTarget{projectID: projectID}
	if len(segments) == 3 {
		// Destination is the collection itself: RFC 4918 §9.9 says the source
		// resource's last path segment is appended.
		return target, nil
	}
	if len(segments) != 4 {
		return nil, errMoveBadDestination
	}

	// TrimSuffix leaves a segment without the suffix untouched.
	fileSegment := strings.TrimSuffix(segments[3], ".ics")
	uid, err := url.PathUnescape(fileSegment)
	if err != nil || uid == "" {
		return nil, errMoveBadDestination
	}
	target.uid = uid
	return target, nil
}

// taskUIDFromRequest extracts the UID segment of a
// /dav/projects/:project/:task request, decoding percent-encoding and
// stripping the trailing .ics suffix. The escaped path is authoritative
// (see TaskHandler): echo's path param decoding is not unambiguous for
// percent-encoded bytes.
func taskUIDFromRequest(c *echo.Context) string {
	esc := c.Request().URL.EscapedPath()
	seg := esc[strings.LastIndex(esc, "/")+1:]
	uid, err := url.PathUnescape(strings.TrimSuffix(seg, ".ics"))
	if err != nil {
		return ""
	}
	return uid
}

// moveFailure is the HTTP outcome of a MOVE gate or lookup. A non-500 status
// is written directly; a 500 carries the underlying cause for the error
// handler and logs.
type moveFailure struct {
	status int
	body   string
	cause  error
}

func writeMoveFailure(c *echo.Context, f *moveFailure) error {
	if f.status == http.StatusInternalServerError && f.cause != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(f.cause)
	}
	return c.String(f.status, f.body)
}

// validateMoveSourceProject turns the route's project lookup result into a
// MOVE response: unknown/non-real source collections are 404 (or 500 on an
// unexpected lookup error).
func validateMoveSourceProject(srcProject *models.ProjectWithTasksAndBuckets, projectErr error, u *user2.User) *moveFailure {
	if projectErr == nil && srcProject != nil && srcProject.ID != 0 && !models.IsPseudoProjectID(srcProject.ID) {
		return nil
	}
	if projectErr != nil && !models.IsErrProjectDoesNotExist(projectErr) {
		log.Errorf("[CALDAV] Failed to load MOVE source project for user %s: %v", u.Username, projectErr)
		return &moveFailure{status: http.StatusInternalServerError, body: "internal server error", cause: projectErr}
	}
	return &moveFailure{status: http.StatusNotFound, body: "Project not found"}
}

// authorizeMoveSource checks the source collection: the caller must read the
// href they already hold (a missing/unreadable source answers 404, matching
// the rest of the CalDAV layer) and write to it because the task leaves it.
// The model's write lock re-checks the source project against the locked row.
func authorizeMoveSource(s *xorm.Session, u *user2.User, srcProject *models.ProjectWithTasksAndBuckets) *moveFailure {
	canRead, _, err := srcProject.CanRead(s, u)
	if err != nil {
		return &moveFailure{status: http.StatusInternalServerError, body: "internal server error", cause: err}
	}
	if !canRead {
		log.Debugf("[CALDAV] MOVE source project %d not readable by user %s", srcProject.ID, u.Username)
		return &moveFailure{status: http.StatusNotFound, body: "Project not found"}
	}

	canWrite, err := denyArchived(srcProject.CanWrite(s, u))
	if err != nil {
		return &moveFailure{status: http.StatusInternalServerError, body: "internal server error", cause: err}
	}
	if !canWrite {
		log.Warningf("[CALDAV] User %s cannot move task out of source project %d", u.Username, srcProject.ID)
		return &moveFailure{status: http.StatusForbidden, body: "Forbidden"}
	}
	return nil
}

// authorizeMoveDestination loads the target project and checks write access.
// The move is a write into the destination, so RFC 4918 §9.9's 403 is the
// answer for a target the caller may not write; a project row that does not
// exist stays a 404.
func authorizeMoveDestination(s *xorm.Session, u *user2.User, target *caldavMoveTarget) *moveFailure {
	destProject, err := models.GetProjectSimpleByID(s, target.projectID)
	if err != nil {
		if models.IsErrProjectDoesNotExist(err) {
			return &moveFailure{status: http.StatusNotFound, body: "Project not found"}
		}
		return &moveFailure{status: http.StatusInternalServerError, body: "internal server error", cause: err}
	}

	canWrite, err := denyArchived(destProject.CanWrite(s, u))
	if err != nil {
		return &moveFailure{status: http.StatusInternalServerError, body: "internal server error", cause: err}
	}
	if !canWrite {
		log.Warningf("[CALDAV] User %s cannot move task into project %d", u.Username, target.projectID)
		return &moveFailure{status: http.StatusForbidden, body: "Forbidden"}
	}
	return nil
}

// moveResolution is the outcome of locating the MOVE's task identity.
type moveResolution struct {
	// source is the task in the source collection that must be moved.
	source *models.Task
	// replay is the same UID already sitting in the destination: a repeated
	// MOVE after a committed but unacknowledged move is an idempotent success.
	replay *models.Task
	// conflict is a different task already occupying the destination UID.
	conflict *models.Task
}

// resolveMoveTask loads the UID's tasks through the access-filtered lookup and
// classifies the request as a move, an idempotent replay, a conflict or a
// missing source. tasks.uid has no unique index, so all candidates matter.
func resolveMoveTask(s *xorm.Session, u *user2.User, srcProjectID int64, srcUID string, target *caldavMoveTarget) (*moveResolution, *moveFailure) {
	tasks, err := models.GetTasksByUIDs(s, []string{srcUID}, u)
	if err != nil {
		log.Errorf("[CALDAV] Failed to look up MOVE source UID %s for user %s: %v", srcUID, u.Username, err)
		return nil, &moveFailure{status: http.StatusInternalServerError, body: "internal server error", cause: err}
	}

	res := &moveResolution{}
	for _, t := range tasks {
		if t.ProjectID == srcProjectID {
			res.source = t
			break
		}
	}

	if res.source == nil {
		// The source href no longer names a task in the source collection.
		for _, t := range tasks {
			if t.ProjectID == target.projectID && t.UID == target.uid {
				res.replay = t
				return res, nil
			}
		}
		log.Debugf("[CALDAV] MOVE source task UID %s not found in project %d for user %s", srcUID, srcProjectID, u.Username)
		return nil, &moveFailure{status: http.StatusNotFound, body: "Task not found"}
	}

	// A different task already carries the destination UID in the target
	// project. Refuse rather than fork the identity (the same rule
	// CreateResource enforces for a reused UID, vikunja#3482).
	for _, t := range tasks {
		if t.ID == res.source.ID {
			continue
		}
		if t.ProjectID == target.projectID && t.UID == target.uid {
			res.conflict = t
			return res, nil
		}
	}
	return res, nil
}

// performTaskMove runs the domain's own update path with the target project.
// The task value is a full row copy so Update writes every column back
// unchanged except the project move side effects (index alias/new index,
// bucket and position reassignment for the target project's manual kanban
// views). UID and ID are untouched, which preserves comments, attachments,
// labels and relations.
func performTaskMove(s *xorm.Session, u *user2.User, source *models.Task, targetProjectID int64) (*models.Task, error) {
	moved := *source
	moved.ProjectID = targetProjectID
	if err := moved.Update(s, u); err != nil {
		return nil, err
	}
	return &moved, nil
}

// handleTaskMove performs an atomic cross-project MOVE of one CalDAV task.
//
// The Request-URI identifies the source task (/dav/projects/<src>/<uid>.ics)
// and the Destination header names the target project and href. Every check
// and write runs in one transaction: a denied permission, a vanished source
// or a conflicting destination rolls everything back, so a MOVE can never
// leave the task half in either project.
func handleTaskMove(c *echo.Context, u *user2.User, srcProject *models.ProjectWithTasksAndBuckets, projectErr error) error {
	srcUID := taskUIDFromRequest(c)
	if srcUID == "" {
		return c.String(http.StatusNotFound, "Task not found")
	}

	target, err := parseMoveDestination(c.Request().Header.Get("Destination"))
	if err != nil {
		log.Debugf("[CALDAV] Rejected MOVE from %s by user %s: %v", c.Request().URL.Path, u.Username, err)
		return c.String(http.StatusBadRequest, "Invalid Destination header")
	}
	if target.uid == "" {
		// MOVE into a collection keeps the source resource name (RFC 4918 §9.9).
		target.uid = srcUID
	}

	if srcProject != nil && srcProject.ID == target.projectID && srcUID == target.uid {
		c.Response().Header().Set("Location", taskURL(target.projectID, &models.Task{UID: srcUID}))
		return c.NoContent(http.StatusNoContent)
	}

	if f := validateMoveSourceProject(srcProject, projectErr, u); f != nil {
		return writeMoveFailure(c, f)
	}
	if models.IsPseudoProjectID(target.projectID) {
		// Favorites and saved filters aggregate tasks; they have no project
		// row to move a task into.
		return c.String(http.StatusNotFound, "Project not found")
	}

	// Overwrite: F asks for a 412 when the destination already exists. We never
	// overwrite (and thereby delete) an existing task through a MOVE.
	overwriteForbidden := strings.EqualFold(strings.TrimSpace(c.Request().Header.Get("Overwrite")), "F")

	s := db.NewSession()
	defer s.Close()

	if f := authorizeMoveSource(s, u, srcProject); f != nil {
		_ = s.Rollback()
		return writeMoveFailure(c, f)
	}
	if f := authorizeMoveDestination(s, u, target); f != nil {
		_ = s.Rollback()
		return writeMoveFailure(c, f)
	}

	resolution, f := resolveMoveTask(s, u, srcProject.ID, srcUID, target)
	if f != nil {
		_ = s.Rollback()
		events.CleanupPending(s)
		return writeMoveFailure(c, f)
	}

	if resolution.replay != nil {
		_ = s.Rollback()
		log.Debugf("[CALDAV] Idempotent MOVE replay: UID %s already in project %d for user %s", srcUID, target.projectID, u.Username)
		c.Response().Header().Set("Location", taskURL(target.projectID, resolution.replay))
		return c.NoContent(http.StatusNoContent)
	}
	if resolution.conflict != nil {
		_ = s.Rollback()
		log.Warningf("[CALDAV] MOVE conflict: UID %s already exists as task %d in project %d for user %s",
			target.uid, resolution.conflict.ID, target.projectID, u.Username)
		if overwriteForbidden {
			return c.String(http.StatusPreconditionFailed, "Destination already exists")
		}
		return c.String(http.StatusConflict, "Destination already exists")
	}

	moved, err := performTaskMove(s, u, resolution.source, target.projectID)
	if err != nil {
		_ = s.Rollback()
		events.CleanupPending(s)
		log.Errorf("[CALDAV] MOVE failed for task %d (UID %s, project %d -> %d) by user %s: %v",
			resolution.source.ID, resolution.source.UID, srcProject.ID, target.projectID, u.Username, err)
		return writeMoveError(c, err)
	}

	if err := s.Commit(); err != nil {
		events.CleanupPending(s)
		log.Errorf("[CALDAV] Failed to commit MOVE of task %d: %v", resolution.source.ID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(err)
	}

	events.DispatchPending(context.Background(), s)

	log.Infof("[CALDAV] Moved task %d (UID %s) from project %d to %d for user %s",
		moved.ID, moved.UID, srcProject.ID, target.projectID, u.Username)

	c.Response().Header().Set("Location", taskURL(target.projectID, moved))
	// The destination resource did not exist under the target collection before
	// this request, so RFC 4918 §9.9.2 answers 201 Created.
	return c.NoContent(http.StatusCreated)
}

// writeMoveError maps model failures from the move transaction onto HTTP
// statuses. Permission and vanished-task races are client errors; everything
// else is a server error after the rollback.
func writeMoveError(c *echo.Context, err error) error {
	switch {
	case models.IsErrGenericForbidden(err):
		return c.String(http.StatusForbidden, "Forbidden")
	case models.IsErrTaskDoesNotExist(err):
		return c.String(http.StatusNotFound, "Task not found")
	default:
		return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(err)
	}
}
