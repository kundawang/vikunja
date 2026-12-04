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
	"time"

	"src.techknowlogick.com/xormigrate"
	"xorm.io/xorm"
)

// taskIdempotencyKey20261204121820 is the project-scoped persistent
// idempotency record for POST /api/v2/projects/{project}/tasks. Its tags must
// match models.TaskIdempotencyKey exactly; the composite unique index is what
// makes concurrent keyed creates collapse to a single task.
type taskIdempotencyKey20261204121820 struct {
	ID             int64     `xorm:"bigint autoincr not null unique pk"`
	ProjectID      int64     `xorm:"bigint not null unique(task_idem_project_key)"`
	IdempotencyKey string    `xorm:"varchar(255) not null unique(task_idem_project_key)"`
	RequestHash    string    `xorm:"varchar(64) not null"`
	TaskID         int64     `xorm:"bigint not null index"`
	CreatedByID    int64     `xorm:"bigint not null"`
	Created        time.Time `xorm:"created not null"`
}

func (taskIdempotencyKey20261204121820) TableName() string {
	return "task_idempotency_keys"
}

func init() {
	migrations = append(migrations, &xormigrate.Migration{
		ID:          "20261204121820",
		Description: "Add project-scoped idempotency keys for task creation",
		Migrate: func(tx *xorm.Engine) error {
			// Brand-new table: plain Sync creates the table together with the
			// composite unique index. No existing indexes can be dropped.
			return tx.Sync(taskIdempotencyKey20261204121820{}) //nolint:forbidigo // brand-new table
		},
		Rollback: func(tx *xorm.Engine) error {
			return tx.DropTables(&taskIdempotencyKey20261204121820{})
		},
	})
}
