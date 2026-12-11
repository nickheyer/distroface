package actions

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nickheyer/distroface/internal/db"
	"github.com/nickheyer/distroface/internal/db/stores"
)

func TestAuditSchedulesFireOncePerCluster(t *testing.T) {
	h := newEmitHarness(t)
	h.commit(h.repo, "main", map[string]string{".distroface/workflows/nightly.yml": auditNightly})
	peer := h.auditPeer()

	minute := time.Now().UTC().Truncate(time.Minute)
	h.m.runSchedules(h.ctx, minute)
	peer.runSchedules(h.ctx, minute)

	_, total, err := h.m.store.ListActionsRuns(h.ctx, stores.ActionsRunListOptions{RepoID: h.repo.ID, Event: "schedule"})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Errorf("one cron minute on two instances started %d runs, want 1", total)
	}
}

func auditCacheCall(t *testing.T, method, url, token string, headers map[string]string, body []byte) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestAuditCacheIsolatedByRef(t *testing.T) {
	h := newResultsHarness(t)
	ctx := t.Context()
	srv := httptest.NewServer(h.m.CacheHandler())
	t.Cleanup(srv.Close)
	base := srv.URL + "/_apis/artifactcache"

	token := func(number int64, ref string) string {
		run := &db.ActionsRun{ID: uuid.New().String(), RepoID: h.repo.ID, Number: number, WorkflowPath: "ci.yml", WorkflowName: "ci", Event: "push", Ref: ref, Status: StatusRunning}
		job := &db.ActionsJob{ID: uuid.New().String(), Name: "build", JobKey: "build", WorkflowJobID: "build", RunsOn: "[]", Needs: "[]", Matrix: "{}",
			Steps: "[]", Outputs: "{}", Annotations: "[]", CallInputs: "{}", Status: StatusRunning, RunnerID: "rn", Attempt: 1}
		if err := h.m.store.CreateActionsRun(ctx, run, []*db.ActionsJob{job}); err != nil {
			t.Fatal(err)
		}
		tok, err := h.m.runtimeToken(job.ID, run.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	feature := token(2, "refs/heads/feature")
	release := token(3, "refs/heads/main")

	payload := []byte("poisoned archive")
	status, reserved := auditCacheCall(t, http.MethodPost, base+"/caches", feature, nil, []byte(`{"key":"deps-abc","version":"v1"}`))
	if status != http.StatusCreated {
		t.Fatalf("feature branch reserve answered %d", status)
	}
	id := int64(reserved["cacheId"].(float64))
	headers := map[string]string{"Content-Range": fmt.Sprintf("bytes 0-%d/*", len(payload)-1)}
	if status, _ := auditCacheCall(t, http.MethodPatch, fmt.Sprintf("%s/caches/%d", base, id), feature, headers, payload); status != http.StatusNoContent {
		t.Fatalf("feature branch upload answered %d", status)
	}
	if status, _ := auditCacheCall(t, http.MethodPost, fmt.Sprintf("%s/caches/%d", base, id), feature, nil, []byte(fmt.Sprintf(`{"size":%d}`, len(payload)))); status != http.StatusNoContent {
		t.Fatalf("feature branch commit answered %d", status)
	}

	status, hit := auditCacheCall(t, http.MethodGet, base+"/cache?keys=deps-abc&version=v1", release, nil, nil)
	if status != http.StatusNoContent {
		t.Errorf("default branch run restored key %v saved by refs/heads/feature (status %d)", hit["cacheKey"], status)
	}
	if status, _ := auditCacheCall(t, http.MethodPost, base+"/caches", release, nil, []byte(`{"key":"deps-abc","version":"v1"}`)); status != http.StatusCreated {
		t.Errorf("default branch run cannot save its own entry for the key, reserve answered %d", status)
	}
}
