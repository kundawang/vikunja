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

package migration

import (
	"testing"

	"code.vikunja.io/api/pkg/db"

	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
	"xorm.io/xorm/schemas"
)

func taskIdempotencyKeysTable20261204121820(t *testing.T, x *xorm.Engine) *schemas.Table {
	t.Helper()
	tables, err := x.DBMetas()
	require.NoError(t, err)
	for _, table := range tables {
		if table.Name == "task_idempotency_keys" {
			return table
		}
	}
	t.Fatal("task_idempotency_keys table not found")
	return nil
}

func TestTaskIdempotencyKeysMigration20261204121820(t *testing.T) {
	x, err := db.CreateTestEngine()
	require.NoError(t, err)

	bean := taskIdempotencyKey20261204121820{}
	t.Cleanup(func() {
		_ = x.DropTables(bean)
	})
	require.NoError(t, x.DropTables(bean))

	found := false
	for _, m := range migrations {
		if m.ID != "20261204121820" {
			continue
		}
		found = true

		require.NoError(t, m.Migrate(x))

		table := taskIdempotencyKeysTable20261204121820(t, x)
		var uniqueKeyIndex *schemas.Index
		for _, index := range table.Indexes {
			if len(index.Cols) == 2 && index.Cols[0] == "project_id" && index.Cols[1] == "idempotency_key" {
				uniqueKeyIndex = index
				break
			}
		}
		require.NotNil(t, uniqueKeyIndex, "composite index on (project_id, idempotency_key) missing; indexes: %+v", table.Indexes)
		require.Equal(t, schemas.UniqueType, uniqueKeyIndex.Type, "(project_id, idempotency_key) must be unique")

		// The unique constraint arbitrates the project-scoped key namespace.
		row := &taskIdempotencyKey20261204121820{
			ProjectID:      1,
			IdempotencyKey: "build-key",
			RequestHash:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			TaskID:         101,
			CreatedByID:    1,
		}
		_, err = x.Insert(row)
		require.NoError(t, err)
		require.NotZero(t, row.ID)

		duplicate := &taskIdempotencyKey20261204121820{
			ProjectID:      1,
			IdempotencyKey: "build-key",
			RequestHash:    "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			TaskID:         102,
			CreatedByID:    1,
		}
		_, err = x.Insert(duplicate)
		require.Error(t, err, "duplicate (project_id, idempotency_key) must be rejected")
		require.True(t,
			db.IsUniqueConstraintError(err, "task_idem_project_key") ||
				db.IsUniqueConstraintError(err, "task_idempotency_keys"),
			"expected a unique-constraint error, got %v", err)

		// The same key in another project is a separate namespace.
		otherProject := &taskIdempotencyKey20261204121820{
			ProjectID:      2,
			IdempotencyKey: "build-key",
			RequestHash:    row.RequestHash,
			TaskID:         103,
			CreatedByID:    1,
		}
		_, err = x.Insert(otherProject)
		require.NoError(t, err)

		count, err := x.Count(&taskIdempotencyKey20261204121820{})
		require.NoError(t, err)
		require.Equal(t, int64(2), count)

		require.NoError(t, m.Rollback(x))
		exists, err := x.IsTableExist(bean)
		require.NoError(t, err)
		require.False(t, exists, "rollback must drop the table")
	}
	require.True(t, found, "migration 20261204121820 not registered")
}
