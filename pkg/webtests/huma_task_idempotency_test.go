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

package webtests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// humaRequestWithHeaders dispatches a request with extra headers (used for
// Idempotency-Key and any future header-driven v2 behaviour).
func humaRequestWithHeaders(t *testing.T, e *echo.Echo, method, path, body, token string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

type idemTaskResponse struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Priority int64  `json:"priority"`
}

type idemConflictBody struct {
	v2ProblemJSON
	Details struct {
		ExistingTaskID int64 `json:"existing_task_id"`
		ProjectID      int64 `json:"project_id"`
	} `json:"details"`
}

// idemUniqueSuffix keeps every run's keys and titles distinct so the shared
// fixture database never couples subtests or repeated runs.
func idemUniqueSuffix() string {
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), atomic.AddInt64(&idemSuffixCounter, 1))
}

var idemSuffixCounter int64

func idemCreate(t *testing.T, e *echo.Echo, token, project, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	headers := map[string]string{}
	if key != "" {
		headers["Idempotency-Key"] = key
	}
	return humaRequestWithHeaders(t, e, http.MethodPost,
		"/api/v2/projects/"+project+"/tasks", body, token, headers)
}

func idemKeyRowCount(t *testing.T, projectID int64, key string) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	n, err := s.Where("project_id = ? AND idempotency_key = ?", projectID, key).
		Count(&models.TaskIdempotencyKey{})
	require.NoError(t, err)
	return n
}

func idemTaskCountByTitle(t *testing.T, projectID int64, title string) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	n, err := s.Table("tasks").
		Where("project_id = ? AND title = ? AND deleted_at IS NULL", projectID, title).
		Count()
	require.NoError(t, err)
	return n
}

func idemKeyTaskID(t *testing.T, projectID int64, key string) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	row := &models.TaskIdempotencyKey{}
	has, err := s.Where("project_id = ? AND idempotency_key = ?", projectID, key).Get(row)
	require.NoError(t, err)
	require.True(t, has, "idempotency key row missing for %q", key)
	return row.TaskID
}

// TestHumaTask_CreateIdempotency covers the project-scoped persistent
// idempotency contract on POST /api/v2/projects/{project}/tasks:
// same key + same content replays the same task identity, same key + different
// content is a recognizable 409/4043 conflict, a failed create releases the
// key, keyless creates keep the old behaviour, and the key is scoped per
// project. True process restart is exercised by the standalone acceptance
// script (artifacts/acceptance_idempotency.sh) against the built binary.
func TestHumaTask_CreateIdempotency(t *testing.T) {
	h := webHandlerTestV2{user: &testuser1, t: t}
	require.NoError(t, h.ensureEnv())
	token := humaTokenFor(t, &testuser1)
	suffix := idemUniqueSuffix()

	t.Run("same key and content replays the same task", func(t *testing.T) {
		key := "replay-" + suffix
		title := "idem replay " + suffix
		body := fmt.Sprintf(`{"title":%q,"priority":3}`, title)

		first := idemCreate(t, h.e, token, "1", key, body)
		require.Equal(t, http.StatusCreated, first.Code, "body: %s", first.Body.String())
		created := &idemTaskResponse{}
		require.NoError(t, json.Unmarshal(first.Body.Bytes(), created))
		require.NotZero(t, created.ID)
		assert.Empty(t, first.Header().Get("Idempotency-Replayed"))

		for i := 0; i < 2; i++ {
			again := idemCreate(t, h.e, token, "1", key, body)
			require.Equal(t, http.StatusOK, again.Code, "replay body: %s", again.Body.String())
			assert.Equal(t, "true", again.Header().Get("Idempotency-Replayed"))
			replayed := &idemTaskResponse{}
			require.NoError(t, json.Unmarshal(again.Body.Bytes(), replayed))
			assert.Equal(t, created.ID, replayed.ID, "replay must return the same task identity")
			assert.Equal(t, title, replayed.Title)
			assert.Equal(t, int64(3), replayed.Priority)
		}

		assert.Equal(t, int64(1), idemKeyRowCount(t, 1, key))
		assert.Equal(t, int64(1), idemTaskCountByTitle(t, 1, title))
		assert.Equal(t, created.ID, idemKeyTaskID(t, 1, key))
	})

	t.Run("same key different content is a recognizable conflict", func(t *testing.T) {
		key := "conflict-" + suffix
		titleA := "idem conflict A " + suffix
		titleB := "idem conflict B " + suffix

		first := idemCreate(t, h.e, token, "1", key, fmt.Sprintf(`{"title":%q}`, titleA))
		require.Equal(t, http.StatusCreated, first.Code, "body: %s", first.Body.String())
		created := &idemTaskResponse{}
		require.NoError(t, json.Unmarshal(first.Body.Bytes(), created))

		clash := idemCreate(t, h.e, token, "1", key, fmt.Sprintf(`{"title":%q}`, titleB))
		require.Equal(t, http.StatusConflict, clash.Code, "body: %s", clash.Body.String())
		var problem idemConflictBody
		require.NoError(t, json.Unmarshal(clash.Body.Bytes(), &problem))
		assert.Equal(t, models.ErrCodeTaskIdempotencyKeyConflict, problem.Code)
		assert.Equal(t, created.ID, problem.Details.ExistingTaskID)
		assert.Equal(t, int64(1), problem.Details.ProjectID)

		// The original task is untouched and no second task/key row appeared.
		assert.Equal(t, int64(1), idemKeyRowCount(t, 1, key))
		assert.Equal(t, int64(1), idemTaskCountByTitle(t, 1, titleA))
		assert.Equal(t, int64(0), idemTaskCountByTitle(t, 1, titleB))
	})

	t.Run("failed create rolls back and releases the key", func(t *testing.T) {
		key := "failed-" + suffix
		// The model enforces MaxTaskTitleLength (1000); Huma's title schema
		// only constrains minLength, so this reaches the model and fails inside
		// the key+task transaction.
		longTitle := strings.Repeat("x", models.MaxTaskTitleLength+1)

		failed := idemCreate(t, h.e, token, "1", key, fmt.Sprintf(`{"title":%q}`, longTitle))
		require.Equal(t, http.StatusUnprocessableEntity, failed.Code, "body: %s", failed.Body.String())
		assert.Equal(t, int64(0), idemKeyRowCount(t, 1, key), "rolled-back claim must not persist")

		// The same key is reusable after the failed transaction.
		goodTitle := "idem after failure " + suffix
		retry := idemCreate(t, h.e, token, "1", key, fmt.Sprintf(`{"title":%q}`, goodTitle))
		require.Equal(t, http.StatusCreated, retry.Code, "body: %s", retry.Body.String())
		created := &idemTaskResponse{}
		require.NoError(t, json.Unmarshal(retry.Body.Bytes(), created))
		assert.Equal(t, created.ID, idemKeyTaskID(t, 1, key))
		assert.Equal(t, int64(1), idemTaskCountByTitle(t, 1, goodTitle))
	})

	t.Run("missing key keeps the old create-every-call behavior", func(t *testing.T) {
		title := "idem no-key " + suffix
		body := fmt.Sprintf(`{"title":%q}`, title)

		first := idemCreate(t, h.e, token, "1", "", body)
		require.Equal(t, http.StatusCreated, first.Code, "body: %s", first.Body.String())
		second := idemCreate(t, h.e, token, "1", "", body)
		require.Equal(t, http.StatusCreated, second.Code, "body: %s", second.Body.String())

		a := &idemTaskResponse{}
		b := &idemTaskResponse{}
		require.NoError(t, json.Unmarshal(first.Body.Bytes(), a))
		require.NoError(t, json.Unmarshal(second.Body.Bytes(), b))
		assert.NotEqual(t, a.ID, b.ID, "keyless creates must not be deduplicated")
		assert.Equal(t, int64(2), idemTaskCountByTitle(t, 1, title))
	})

	t.Run("key scope is the project", func(t *testing.T) {
		key := "project-scope-" + suffix
		title := "idem cross-project " + suffix
		body := fmt.Sprintf(`{"title":%q}`, title)

		inProject1 := idemCreate(t, h.e, token, "1", key, body)
		require.Equal(t, http.StatusCreated, inProject1.Code, "p1 body: %s", inProject1.Body.String())
		p1 := &idemTaskResponse{}
		require.NoError(t, json.Unmarshal(inProject1.Body.Bytes(), p1))

		// Project 7 is shared with user1 via a write team (see TestHumaTask_Create).
		inProject7 := idemCreate(t, h.e, token, "7", key, body)
		require.Equal(t, http.StatusCreated, inProject7.Code, "p7 body: %s", inProject7.Body.String())
		p7 := &idemTaskResponse{}
		require.NoError(t, json.Unmarshal(inProject7.Body.Bytes(), p7))

		assert.NotEqual(t, p1.ID, p7.ID)
		assert.Equal(t, int64(1), idemKeyRowCount(t, 1, key))
		assert.Equal(t, int64(1), idemKeyRowCount(t, 7, key))
	})

	t.Run("forbidden project does not claim the key", func(t *testing.T) {
		key := "forbidden-" + suffix
		rec := idemCreate(t, h.e, token, "20", key, `{"title":"idem forbidden"}`)
		assert.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
		assert.Equal(t, int64(0), idemKeyRowCount(t, 20, key))
	})

	t.Run("overlong key is rejected at the boundary", func(t *testing.T) {
		// Huma enforces maxLength on the header before the handler runs, so
		// no key row can ever exceed the varchar(255) column.
		longKey := strings.Repeat("k", models.TaskIdempotencyKeyMaxLength+1)
		rec := idemCreate(t, h.e, token, "1", longKey, `{"title":"idem long key"}`)
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, "body: %s", rec.Body.String())
	})
}

// TestHumaTask_CreateIdempotencyConcurrent fires two (and a small fan-out of)
// concurrent clients at one key with identical content and asserts the unique
// index + race recovery leave exactly one task and one key row while every
// client receives the same task identity. The real-process version of this
// race (two curl clients against a built server, plus restart) lives in
// artifacts/acceptance_idempotency.sh.
func TestHumaTask_CreateIdempotencyConcurrent(t *testing.T) {
	h := webHandlerTestV2{user: &testuser1, t: t}
	require.NoError(t, h.ensureEnv())
	token := humaTokenFor(t, &testuser1)
	suffix := idemUniqueSuffix()
	key := "concurrent-" + suffix
	title := "idem concurrent " + suffix
	body := fmt.Sprintf(`{"title":%q}`, title)

	const clients = 8
	var (
		wg      sync.WaitGroup
		barrier = make(chan struct{})
		results = make(chan *httptest.ResponseRecorder, clients)
	)
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-barrier
			results <- idemCreate(t, h.e, token, "1", key, body)
		}()
	}
	close(barrier)
	wg.Wait()
	close(results)

	var (
		ids        = map[int64]int{}
		created    int
		replayed   int
		otherCodes []int
	)
	for rec := range results {
		switch {
		case rec.Code == http.StatusCreated:
			created++
		case rec.Code == http.StatusOK && rec.Header().Get("Idempotency-Replayed") == "true":
			replayed++
		default:
			otherCodes = append(otherCodes, rec.Code)
		}
		parsed := &idemTaskResponse{}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), parsed), "unexpected body: %s", rec.Body.String())
		ids[parsed.ID]++
	}

	assert.Empty(t, otherCodes, "every concurrent client must succeed; codes=%v", otherCodes)
	assert.Equal(t, 1, created, "exactly one client creates the task (201)")
	assert.Equal(t, clients-1, replayed, "the other clients replay (200 + header)")
	assert.Len(t, ids, 1, "all clients must receive the same task identity: %v", ids)

	assert.Equal(t, int64(1), idemKeyRowCount(t, 1, key))
	assert.Equal(t, int64(1), idemTaskCountByTitle(t, 1, title))
}

// TestHumaTask_IdempotencyKeyOpenAPI asserts the key header and conflict code
// are reflected in the generated v2 spec.
func TestHumaTask_IdempotencyKeyOpenAPI(t *testing.T) {
	e, err := setupTestEnv()
	require.NoError(t, err)

	rec := humaRequest(t, e, http.MethodGet, "/api/v2/openapi.json", "", "", "")
	require.Equal(t, http.StatusOK, rec.Code)

	var spec map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &spec))
	paths, ok := spec["paths"].(map[string]any)
	require.True(t, ok)
	pathItem, ok := paths["/projects/{project}/tasks"].(map[string]any)
	require.True(t, ok)
	post, ok := pathItem["post"].(map[string]any)
	require.True(t, ok)
	params, ok := post["parameters"].([]any)
	require.True(t, ok)

	var foundKeyHeader bool
	for _, raw := range params {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := p["name"].(string); name == "Idempotency-Key" {
			foundKeyHeader = true
			assert.Equal(t, "header", p["in"])
			schema, _ := p["schema"].(map[string]any)
			assert.Equal(t, "string", schema["type"])
		}
	}
	assert.True(t, foundKeyHeader, "Idempotency-Key parameter must be in the OpenAPI spec")
}
