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

package models

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHashTaskCreateContent(t *testing.T) {
	base := &Task{
		Title:       "Ship idempotency",
		Description: "<p>same body</p>",
		ProjectID:   1,
		Priority:    2,
		DueDate:     time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC),
	}

	first := HashTaskCreateContent(base)
	assert.Len(t, first, 64, "sha256 hex")

	// An identical request (new struct, same content) hashes the same.
	same := &Task{
		Title:       "Ship idempotency",
		Description: "<p>same body</p>",
		ProjectID:   1,
		Priority:    2,
		DueDate:     time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC),
	}
	assert.Equal(t, first, HashTaskCreateContent(same))

	// Echoing server-assigned/read-only fields from a previous response must
	// not change the hash (a retried client may round-trip them).
	withServerFields := *base
	withServerFields.ID = 4242
	withServerFields.Index = 7
	withServerFields.Created = time.Now()
	withServerFields.Updated = time.Now()
	withServerFields.UID = "uid-from-server"
	withServerFields.Identifier = "TEST1-7"
	withServerFields.Positions = []*TaskPosition{{TaskID: 4242, Position: 1.5}}
	withServerFields.CreatedByID = 1
	assert.Equal(t, first, HashTaskCreateContent(&withServerFields))

	// Any meaningful content change changes the hash.
	for _, mutate := range []func(*Task){
		func(t *Task) { t.Title = "Ship idempotency - changed" },
		func(t *Task) { t.Description = "<p>different body</p>" },
		func(t *Task) { t.ProjectID = 2 },
		func(t *Task) { t.Priority = 3 },
		func(t *Task) { t.DueDate = t.DueDate.Add(time.Hour) },
		func(t *Task) { t.Done = true },
	} {
		changed := *base
		mutate(&changed)
		assert.NotEqual(t, first, HashTaskCreateContent(&changed), "mutation must change the hash")
	}
}

func TestErrTaskIdempotencyKeyConflictHTTPError(t *testing.T) {
	err := ErrTaskIdempotencyKeyConflict{ProjectID: 7, Key: "abc", TaskID: 99}
	httpErr := err.HTTPError()
	assert.Equal(t, http.StatusConflict, httpErr.HTTPCode)
	assert.Equal(t, ErrCodeTaskIdempotencyKeyConflict, httpErr.Code)
	assert.Equal(t, 4043, ErrCodeTaskIdempotencyKeyConflict)

	details, ok := httpErr.Details.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, int64(7), details["project_id"])
	assert.Equal(t, "abc", details["idempotency_key"])
	assert.Equal(t, int64(99), details["existing_task_id"])

	assert.True(t, IsErrTaskIdempotencyKeyConflict(err))
	assert.False(t, IsErrTaskIdempotencyKeyConflict(ErrTaskDoesNotExist{}))
}

func TestIsTaskIdempotencyKeyDuplicate(t *testing.T) {
	cases := map[string]string{
		"sqlite columns":      "UNIQUE constraint failed: task_idempotency_keys.project_id, task_idempotency_keys.idempotency_key",
		"postgres constraint": `ERROR: duplicate key value violates unique constraint "task_idem_project_key" (SQLSTATE 23505)`,
		"mysql index name":    "Error 1062 (23000): Duplicate entry '1-k' for key 'task_idempotency_keys.task_idem_project_key'",
		"mysql generic table": "Error 1062: Duplicate entry for key 'task_idempotency_keys'",
		"unrelated sqlite":    "UNIQUE constraint failed: tasks.project_id, tasks.index",
		"unrelated postgres":  `duplicate key value violates unique constraint "tasks_project_index"`,
		"unrelated mysql":     "Error 1062: Duplicate entry '1-2' for key 'tasks.tasks_project_index'",
	}
	for name, msg := range cases {
		got := IsTaskIdempotencyKeyDuplicate(assertError(msg))
		want := name == "sqlite columns" || name == "postgres constraint" || name == "mysql index name" || name == "mysql generic table"
		assert.Equal(t, want, got, name)
	}
}

// assertError turns a message string into an error without importing errors in
// the table literal above.
func assertError(msg string) error { return &stringError{msg: msg} }

type stringError struct{ msg string }

func (e *stringError) Error() string { return e.msg }
