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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/web"

	"xorm.io/xorm"
)

// TaskIdempotencyKeyMaxLength bounds the client-supplied idempotency key. It
// matches the varchar(255) column and the maxLength on the v2 header param.
const TaskIdempotencyKeyMaxLength = 255

// TaskIdempotencyKey is the persistent, project-scoped record of an
// Idempotency-Key used while creating a task through
// POST /api/v2/projects/{project}/tasks.
//
// The composite unique index on (project_id, idempotency_key) is the arbiter
// for concurrent requests: only one transaction can claim a key, and a loser
// re-reads the winner's committed row. The key row is inserted in the same
// transaction as the task, so a failed task creation rolls the claim back and
// the key stays reusable — a failed transaction never holds a key. The row is
// durable across process restarts, so a retried request after a timeout or a
// server restart replays the original task instead of creating a duplicate.
type TaskIdempotencyKey struct {
	ID int64 `xorm:"bigint autoincr not null unique pk" json:"-"`
	// ProjectID scopes the key: the same key string in different projects is
	// an independent namespace and may create independent tasks.
	ProjectID      int64     `xorm:"bigint not null unique(task_idem_project_key)" json:"-"`
	IdempotencyKey string    `xorm:"varchar(255) not null unique(task_idem_project_key)" json:"-"`
	RequestHash    string    `xorm:"varchar(64) not null" json:"-"`
	TaskID         int64     `xorm:"bigint not null index" json:"-"`
	CreatedByID    int64     `xorm:"bigint not null" json:"-"`
	Created        time.Time `xorm:"created not null" json:"-"`
}

func (*TaskIdempotencyKey) TableName() string { return "task_idempotency_keys" }

// HashTaskCreateContent returns a stable SHA-256 hex digest of the content a
// task-create request carries. Server-assigned and response-only fields are
// zeroed first so a retry that echoes read-only values (id, index, timestamps,
// positions, expansions) hashes identically to the original request. The
// description is expected to already have gone through the route's rich-text
// normalization (markdown -> HTML) when format=markdown was requested, so the
// hash reflects what is actually persisted.
func HashTaskCreateContent(t *Task) string {
	c := *t

	c.ID = 0
	c.Index = 0
	c.UID = ""
	c.Created = time.Time{}
	c.Updated = time.Time{}
	c.DeletedAt = time.Time{}
	c.CreatedByID = 0
	c.CreatedBy = nil
	c.DeletedBy = nil
	c.DeletedByID = 0
	c.Identifier = ""
	c.Position = 0
	c.Positions = nil
	c.BucketID = 0
	c.Buckets = nil
	c.Comments = nil
	c.CommentCount = nil
	c.TimeEntriesCount = nil
	c.Attachments = nil
	c.RelatedTasks = nil
	c.Reactions = nil
	c.Subscription = nil
	c.IsFavorite = false
	c.IsUnread = nil
	c.Expand = nil
	// Reminders and Assignees are request content the create pipeline
	// persists, so they stay part of the hash. Labels are bound but managed
	// through their own endpoints; keeping them means two payloads that differ
	// in the label list are treated as different content, which is the safe
	// direction for a conflict signal.

	b, err := json.Marshal(&c)
	if err != nil {
		// Task is a plain JSON struct; this cannot happen for a request bound
		// by Huma. Hash the title anyway so two requests still compare.
		log.Errorf("Could not canonicalize task for idempotency hash: %s", err)
		b = []byte("title:" + t.Title)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ErrTaskIdempotencyKeyRace marks a lost unique-index race while claiming an
// idempotency key. The caller must roll the session back and retry; the next
// pass reads the winner's committed row and replays or conflicts.
type ErrTaskIdempotencyKeyRace struct {
	Err error
}

func (e *ErrTaskIdempotencyKeyRace) Error() string {
	return fmt.Sprintf("task idempotency key race: %v", e.Err)
}

func (e *ErrTaskIdempotencyKeyRace) Unwrap() error { return e.Err }

// IsTaskIdempotencyKeyDuplicate reports whether err is a unique-constraint
// violation on task_idempotency_keys(project_id, idempotency_key) across
// MySQL/MariaDB, PostgreSQL and SQLite. The constraint/index name is reported
// by MySQL and Postgres; SQLite reports the table and columns instead.
func IsTaskIdempotencyKeyDuplicate(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "task_idem_project_key") {
		return true
	}
	return strings.Contains(msg, "task_idempotency_keys") &&
		(strings.Contains(msg, "unique constraint failed") ||
			strings.Contains(msg, "duplicate key value violates unique constraint") ||
			strings.Contains(msg, "error 1062") ||
			strings.Contains(msg, "duplicate entry"))
}

// TaskIdempotentCreateOutcome describes one keyed-create attempt.
type TaskIdempotentCreateOutcome struct {
	// Created is the task inserted by a winning attempt (the request task
	// pointer, now carrying its server-assigned ID and index).
	Created *Task
	// Key is the idempotency record: the newly inserted claim on a winning
	// attempt, or the existing committed row on a replay/conflict lookup.
	Key *TaskIdempotencyKey
	// Replayed is true when the key already existed with the same content
	// hash; no task was inserted by this attempt.
	Replayed bool
}

// CreateTaskWithIdempotencyKey runs one keyed-create attempt inside s. The
// caller owns the transaction and has already enforced create permission via
// Task.CanCreate. This function never commits or rolls back.
//
// Flow: look up the key; a matching row replays its task identity; a mismatched
// hash returns ErrTaskIdempotencyKeyConflict; otherwise insert the key claim
// and create the task in the same transaction, then backfill the task id on
// the claim. A concurrent claim loss is returned as *ErrTaskIdempotencyKeyRace
// so the caller can roll back and retry.
func CreateTaskWithIdempotencyKey(s *xorm.Session, t *Task, a web.Auth, key, requestHash string) (*TaskIdempotentCreateOutcome, error) {
	projectID := t.ProjectID

	existing := &TaskIdempotencyKey{}
	has, err := s.Where("project_id = ? AND idempotency_key = ?", projectID, key).Get(existing)
	if err != nil {
		return nil, err
	}
	if has {
		if existing.RequestHash != requestHash {
			return nil, ErrTaskIdempotencyKeyConflict{
				ProjectID: projectID,
				Key:       key,
				TaskID:    existing.TaskID,
			}
		}
		return &TaskIdempotentCreateOutcome{Key: existing, Replayed: true}, nil
	}

	claim := &TaskIdempotencyKey{
		ProjectID:      projectID,
		IdempotencyKey: key,
		RequestHash:    requestHash,
		TaskID:         0,
		CreatedByID:    a.GetID(),
	}
	if _, err := s.Insert(claim); err != nil {
		if IsTaskIdempotencyKeyDuplicate(err) {
			return nil, &ErrTaskIdempotencyKeyRace{Err: err}
		}
		return nil, err
	}

	// Same transaction as the claim: any failure here rolls the key insert
	// back too, so the key is never held by a failed create.
	if err := t.Create(s, a); err != nil {
		return nil, err
	}

	if _, err := s.ID(claim.ID).Cols("task_id").Update(&TaskIdempotencyKey{TaskID: t.ID}); err != nil {
		return nil, err
	}
	claim.TaskID = t.ID

	return &TaskIdempotentCreateOutcome{Created: t, Key: claim}, nil
}
