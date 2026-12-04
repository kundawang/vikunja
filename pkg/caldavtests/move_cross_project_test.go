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

package caldavtests

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Projects 36 and 38 are both owned by the default CalDAV test user (user15);
// project 37 is owned by user16 and user15 has no membership, while project
// 35 grants user15 read-only access (users_projects permission 0).
const (
	crossMoveSourceProjectID    = 36
	crossMoveTargetProjectID    = 38
	crossMoveNoAccessProjectID  = 37
	crossMoveReadOnlyProjectID  = 35
	crossMoveTestUserID         = int64(15)
	crossMoveDestinationBaseURL = "https://localhost"
)

// crossMoveRequest sends a WebDAV MOVE request. The Destination header is required
// by RFC 4918 §9.9 and is passed verbatim (absolute URI or absolute path).
func crossMoveRequest(t *testing.T, e *echo.Echo, srcPath, destination string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	hdrs := map[string]string{"Destination": destination}
	for k, v := range headers {
		hdrs[k] = v
	}
	return caldavRequest(t, e, "MOVE", srcPath, "", hdrs)
}

func crossMoveTaskPath(projectID int, uid string) string {
	return "/dav/projects/" + strconv.Itoa(projectID) + "/" + uid + ".ics"
}

func crossDBTaskByUID(t *testing.T, uid string) *models.Task {
	t.Helper()
	s := db.NewSession()
	defer s.Close()

	task := &models.Task{}
	has, err := s.Where("uid = ?", uid).Get(task)
	require.NoError(t, err)
	require.True(t, has, "expected a task with UID %q in the database", uid)
	return task
}

func crossDBCountTasksByUID(t *testing.T, uid string) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()

	n, err := s.Where("uid = ?", uid).Count(&models.Task{})
	require.NoError(t, err)
	return n
}

func crossDBCountRows(t *testing.T, bean interface{}, where string, args ...interface{}) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()

	n, err := s.Where(where, args...).Count(bean)
	require.NoError(t, err)
	return n
}

// crossSeedTaskLeftovers attaches a comment, an attachment (file 1 exists in the
// files fixture) and a relation to a task so a move can prove they survive.
func crossSeedTaskLeftovers(t *testing.T, taskID int64) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()

	comment := &models.TaskComment{
		Comment:  "move-preserved-comment",
		AuthorID: crossMoveTestUserID,
		TaskID:   taskID,
	}
	_, err := s.Insert(comment)
	require.NoError(t, err)

	attachment := &models.TaskAttachment{
		TaskID:      taskID,
		FileID:      1,
		CreatedByID: crossMoveTestUserID,
	}
	_, err = s.Insert(attachment)
	require.NoError(t, err)

	relation := &models.TaskRelation{
		TaskID:       taskID,
		OtherTaskID:  41, // fixture task in project 36 with existing relations
		RelationKind: models.RelationKindRelated,
		CreatedByID:  crossMoveTestUserID,
	}
	_, err = s.Insert(relation)
	require.NoError(t, err)

	require.NoError(t, s.Commit())
}

// TestCalDAVMoveCrossProjectAcceptance verifies the in-house RFC 4918 MOVE support the
// CalDAV drag between two project calendars relies on (vikunja#4528).
func TestCalDAVMoveCrossProjectAcceptance(t *testing.T) {
	t.Run("MOVE between two owned projects preserves identity comments attachments and relations", func(t *testing.T) {
		e := setupTestEnv(t)

		const uid = "move-happy-uid"
		srcPath := crossMoveTaskPath(crossMoveSourceProjectID, uid)
		dstPath := crossMoveTaskPath(crossMoveTargetProjectID, uid)

		created := caldavPUT(t, e, srcPath, NewVTodo(uid, "Move Me Across Projects").
			Description("A task that will be moved").
			Priority(2).
			Build())
		require.Equal(t, http.StatusCreated, created.Code, "create source task: %s", created.Body.String())

		before := crossDBTaskByUID(t, uid)
		require.Equal(t, int64(crossMoveSourceProjectID), before.ProjectID)
		crossSeedTaskLeftovers(t, before.ID)

		// Clients send the Destination as an absolute URI built from their base URL.
		rec := crossMoveRequest(t, e, srcPath, crossMoveDestinationBaseURL+dstPath, nil)
		assert.Equal(t, http.StatusCreated, rec.Code,
			"first MOVE should answer 201 Created; body: %s", rec.Body.String())
		assert.Contains(t, rec.Header().Get("Location"), dstPath,
			"MOVE response should point at the new href, got %q", rec.Header().Get("Location"))

		// The same row, same numeric ID and same UID now belong to project 38.
		after := crossDBTaskByUID(t, uid)
		assert.Equal(t, before.ID, after.ID, "MOVE must not create a new task row")
		assert.Equal(t, uid, after.UID, "task UID must be preserved")
		assert.Equal(t, int64(crossMoveTargetProjectID), after.ProjectID, "task must belong to the target project")

		// Comments, attachments and relations are keyed by task_id and survive.
		assert.Equal(t, int64(1), crossDBCountRows(t, &models.TaskComment{}, "task_id = ?", before.ID),
			"comment must survive the move")
		assert.Equal(t, int64(1), crossDBCountRows(t, &models.TaskAttachment{}, "task_id = ?", before.ID),
			"attachment must survive the move")
		assert.Equal(t, int64(1), crossDBCountRows(t, &models.TaskRelation{}, "task_id = ? AND other_task_id = ?", before.ID, 41),
			"relation must survive the move")

		// The canonical move re-homes the task in the target kanban view's
		// bucket. Project 38's manual kanban view is fixture id 152 with
		// default bucket 39 (see db/fixtures/project_views.yml, buckets.yml).
		assert.Equal(t, int64(1), crossDBCountRows(t, &models.TaskBucket{}, "task_id = ? AND project_view_id = ?", before.ID, 152),
			"task must have a bucket membership in the target project's kanban view")
		assert.Equal(t, int64(1), crossDBCountRows(t, &models.TaskPosition{}, "task_id = ? AND project_view_id = ?", before.ID, 152),
			"task must have a position row in the target project's kanban view")

		// New href serves the same UID/content; the old href is gone.
		getNew := caldavGET(t, e, dstPath)
		assert.Equal(t, http.StatusOK, getNew.Code, "GET new href: %s", getNew.Body.String())
		body := getNew.Body.String()
		assert.Contains(t, body, "UID:"+uid)
		assert.Contains(t, body, "Move Me Across Projects")

		assert.Equal(t, http.StatusNotFound, caldavGET(t, e, srcPath).Code,
			"old source href must no longer resolve")

		// Collection listings and calendar-query REPORTs follow the new project.
		listTarget := caldavGET(t, e, "/dav/projects/"+strconv.Itoa(crossMoveTargetProjectID))
		assert.Equal(t, http.StatusOK, listTarget.Code)
		assert.Contains(t, listTarget.Body.String(), uid, "target collection must list the moved task")

		listSource := caldavGET(t, e, "/dav/projects/"+strconv.Itoa(crossMoveSourceProjectID))
		assert.Equal(t, http.StatusOK, listSource.Code)
		assert.NotContains(t, listSource.Body.String(), uid, "source collection must no longer list the moved task")

		reportTarget := caldavREPORT(t, e, "/dav/projects/38/", ReportCalendarQuery)
		assert.Equal(t, http.StatusMultiStatus, reportTarget.Code)
		assert.Contains(t, reportTarget.Body.String(), uid)

		reportSource := caldavREPORT(t, e, "/dav/projects/36/", ReportCalendarQuery)
		assert.Equal(t, http.StatusMultiStatus, reportSource.Code)
		assert.NotContains(t, reportSource.Body.String(), uid)
	})

	t.Run("repeated MOVE is idempotent and never duplicates the task", func(t *testing.T) {
		e := setupTestEnv(t)

		const uid = "move-repeat-uid"
		srcPath := crossMoveTaskPath(crossMoveSourceProjectID, uid)
		dstPath := crossMoveTaskPath(crossMoveTargetProjectID, uid)

		created := caldavPUT(t, e, srcPath, NewVTodo(uid, "Repeat Move").Build())
		require.Equal(t, http.StatusCreated, created.Code)
		taskID := crossDBTaskByUID(t, uid).ID

		// First move using a path-only Destination (also a legal RFC 4918 form).
		first := crossMoveRequest(t, e, srcPath, dstPath, nil)
		require.Equal(t, http.StatusCreated, first.Code, "first MOVE: %s", first.Body.String())

		// The client retries the exact same request after a lost response.
		repeat := crossMoveRequest(t, e, srcPath, dstPath, nil)
		assert.Equal(t, http.StatusNoContent, repeat.Code,
			"repeated MOVE of an already-moved task should be a clear 204; body: %s", repeat.Body.String())

		// A retry from the new href onto itself is the same-resource no-op.
		self := crossMoveRequest(t, e, dstPath, dstPath, nil)
		assert.Equal(t, http.StatusNoContent, self.Code)

		// Still exactly one task row, still the same identity, in the target.
		assert.Equal(t, int64(1), crossDBCountTasksByUID(t, uid), "repeated MOVE must not fork the task")
		after := crossDBTaskByUID(t, uid)
		assert.Equal(t, taskID, after.ID)
		assert.Equal(t, int64(crossMoveTargetProjectID), after.ProjectID)

		assert.Equal(t, http.StatusOK, caldavGET(t, e, dstPath).Code)
		assert.Equal(t, http.StatusNotFound, caldavGET(t, e, srcPath).Code)
	})

	t.Run("MOVE to a project the user cannot write is denied and leaves both projects unchanged", func(t *testing.T) {
		e := setupTestEnv(t)

		// Project 37 exists but user15 has no membership at all.
		const uidNoAccess = "move-noaccess-uid"
		srcPath := crossMoveTaskPath(crossMoveSourceProjectID, uidNoAccess)
		dstNoAccess := crossMoveTaskPath(crossMoveNoAccessProjectID, uidNoAccess)

		created := caldavPUT(t, e, srcPath, NewVTodo(uidNoAccess, "Denied Target").Build())
		require.Equal(t, http.StatusCreated, created.Code)
		taskID := crossDBTaskByUID(t, uidNoAccess).ID

		rec := crossMoveRequest(t, e, srcPath, dstNoAccess, nil)
		// RFC 4918 allows 403 for insufficient destination privileges; the
		// CalDAV layer also collapses unreadable collections to 404 to avoid
		// existence oracles. Either denial is acceptable, but no move may happen.
		assert.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, rec.Code,
			"unauthorized target should be denied with 403 or 404, got %d body: %s", rec.Code, rec.Body.String())

		after := crossDBTaskByUID(t, uidNoAccess)
		assert.Equal(t, taskID, after.ID)
		assert.Equal(t, int64(crossMoveSourceProjectID), after.ProjectID, "denied MOVE must leave the task in the source project")
		assert.Equal(t, http.StatusOK, caldavGET(t, e, srcPath).Code)
		assert.Equal(t, http.StatusNotFound, caldavGET(t, e, dstNoAccess).Code)
		assert.Equal(t, int64(0), crossDBCountRows(t, &models.Task{}, "uid = ? AND project_id = ?", uidNoAccess, crossMoveNoAccessProjectID))

		// Project 35 is readable by user15 (permission 0) but not writable:
		// the precise write-permission gate answers 403.
		const uidReadOnly = "move-readonly-uid"
		srcRO := crossMoveTaskPath(crossMoveSourceProjectID, uidReadOnly)
		dstRO := crossMoveTaskPath(crossMoveReadOnlyProjectID, uidReadOnly)

		createdRO := caldavPUT(t, e, srcRO, NewVTodo(uidReadOnly, "Read Only Target").Build())
		require.Equal(t, http.StatusCreated, createdRO.Code)
		roID := crossDBTaskByUID(t, uidReadOnly).ID

		recRO := crossMoveRequest(t, e, srcRO, dstRO, nil)
		assert.Equal(t, http.StatusForbidden, recRO.Code,
			"read-only destination must answer 403; body: %s", recRO.Body.String())

		afterRO := crossDBTaskByUID(t, uidReadOnly)
		assert.Equal(t, roID, afterRO.ID)
		assert.Equal(t, int64(crossMoveSourceProjectID), afterRO.ProjectID)
		assert.Equal(t, http.StatusOK, caldavGET(t, e, srcRO).Code)
	})

	t.Run("MOVE from a vanished source returns 404 with no half move", func(t *testing.T) {
		e := setupTestEnv(t)

		const uid = "move-gone-uid"
		srcPath := crossMoveTaskPath(crossMoveSourceProjectID, uid)
		dstPath := crossMoveTaskPath(crossMoveTargetProjectID, uid)

		rec := crossMoveRequest(t, e, srcPath, dstPath, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code,
			"MOVE of a missing source must be 404; body: %s", rec.Body.String())
		assert.Equal(t, int64(0), crossDBCountTasksByUID(t, uid), "no task may be created by a failed MOVE")
	})

	t.Run("MOVE into a conflicting same-UID destination is rejected atomically", func(t *testing.T) {
		e := setupTestEnv(t)

		const uid = "move-conflict-uid"
		srcPath := crossMoveTaskPath(crossMoveSourceProjectID, uid)
		dstPath := crossMoveTaskPath(crossMoveTargetProjectID, uid)

		created := caldavPUT(t, e, srcPath, NewVTodo(uid, "Source Task").Build())
		require.Equal(t, http.StatusCreated, created.Code)
		source := crossDBTaskByUID(t, uid)

		// A different task already occupies the destination UID in project 38.
		conflict := &models.Task{Title: "Existing Target Same UID", UID: uid, ProjectID: crossMoveTargetProjectID}
		s := db.NewSession()
		require.NoError(t, conflict.Create(s, &testuser15))
		require.NoError(t, s.Commit())
		s.Close()
		conflictID := conflict.ID

		rec := crossMoveRequest(t, e, srcPath, dstPath, nil)
		assert.Equal(t, http.StatusConflict, rec.Code,
			"default Overwrite (T) must still refuse to clobber an existing UID; body: %s", rec.Body.String())

		recF := crossMoveRequest(t, e, srcPath, dstPath, map[string]string{"Overwrite": "F"})
		assert.Equal(t, http.StatusPreconditionFailed, recF.Code,
			"Overwrite: F with an existing destination must be 412; body: %s", recF.Body.String())

		// Both rows remain exactly where they were: no half move, no deletion.
		sourceAfter := crossDBTaskByID(t, source.ID)
		assert.Equal(t, int64(crossMoveSourceProjectID), sourceAfter.ProjectID)
		conflictAfter := crossDBTaskByID(t, conflictID)
		assert.Equal(t, int64(crossMoveTargetProjectID), conflictAfter.ProjectID)
		assert.Equal(t, int64(2), crossDBCountTasksByUID(t, uid))
		// The source href still resolves to the original task. (The destination
		// href is intentionally ambiguous while two rows share a UID - tasks.uid
		// has no unique index - which is exactly why the move is refused.)
		assert.Equal(t, http.StatusOK, caldavGET(t, e, srcPath).Code)
	})

	t.Run("the PUT fallback has a defined result before and after the move", func(t *testing.T) {
		e := setupTestEnv(t)

		// Original bug sequence: same-UID PUT at the destination while the task
		// still lives in the source must stay a 404 (no #3482 fork) instead of
		// silently creating a second task.
		const staleUID = "move-put-stale-uid"
		staleSrc := crossMoveTaskPath(crossMoveSourceProjectID, staleUID)
		staleDst := crossMoveTaskPath(crossMoveTargetProjectID, staleUID)

		require.Equal(t, http.StatusCreated,
			caldavPUT(t, e, staleSrc, NewVTodo(staleUID, "Stale PUT").Build()).Code)
		stalePUT := caldavPUT(t, e, staleDst, NewVTodo(staleUID, "Stale PUT Completed").Status("COMPLETED").Build())
		assert.Equal(t, http.StatusNotFound, stalePUT.Code,
			"same-UID PUT into a non-containing project must remain 404; body: %s", stalePUT.Body.String())
		assert.Equal(t, int64(1), crossDBCountTasksByUID(t, staleUID))
		assert.Equal(t, int64(crossMoveSourceProjectID), crossDBTaskByUID(t, staleUID).ProjectID)

		// After a successful MOVE, a PUT to the NEW href is a normal update.
		const uid = "move-put-fallback-uid"
		srcPath := crossMoveTaskPath(crossMoveSourceProjectID, uid)
		dstPath := crossMoveTaskPath(crossMoveTargetProjectID, uid)

		require.Equal(t, http.StatusCreated,
			caldavPUT(t, e, srcPath, NewVTodo(uid, "Before Move").Build()).Code)
		require.Equal(t, http.StatusCreated, crossMoveRequest(t, e, srcPath, dstPath, nil).Code)

		updated := caldavPUT(t, e, dstPath, NewVTodo(uid, "After Move PUT Update").Build())
		assert.True(t, updated.Code >= 200 && updated.Code < 300,
			"PUT to the post-move href should update the task, got %d body: %s", updated.Code, updated.Body.String())
		got := caldavGET(t, e, dstPath)
		assert.Equal(t, http.StatusOK, got.Code)
		assert.Contains(t, got.Body.String(), "After Move PUT Update")

		// A late PUT still addressed to the OLD href is the stale-href fallback:
		// clear 404 and no duplicate in the source collection.
		lateStale := caldavPUT(t, e, srcPath, NewVTodo(uid, "Late Stale PUT").Build())
		assert.Equal(t, http.StatusNotFound, lateStale.Code,
			"PUT to the pre-move href must 404 after the move; body: %s", lateStale.Body.String())
		assert.Equal(t, int64(1), crossDBCountTasksByUID(t, uid))
		assert.Equal(t, int64(crossMoveTargetProjectID), crossDBTaskByUID(t, uid).ProjectID)
	})
}

func crossDBTaskByID(t *testing.T, id int64) *models.Task {
	t.Helper()
	s := db.NewSession()
	defer s.Close()

	task := &models.Task{}
	has, err := s.ID(id).Get(task)
	require.NoError(t, err)
	require.True(t, has, "expected task with id %d", id)
	return task
}
