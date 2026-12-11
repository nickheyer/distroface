package actions

import (
	"slices"
	"testing"
	"time"

	"github.com/nickheyer/distroface/internal/db"
	"net/http"
	"net/http/httptest"
)

func TestCacheSignature(t *testing.T) {
	key := []byte("test-key")
	now := time.Unix(1_700_000_000, 0)
	exp := now.Add(time.Hour).Unix()
	sig := cacheSignature(key, 42, "job-a", exp)
	if !verifyCacheSignature(key, 42, "job-a", exp, sig, now) {
		t.Fatal("valid signature rejected")
	}
	if verifyCacheSignature(key, 43, "job-a", exp, sig, now) {
		t.Error("signature accepted for another id")
	}
	if verifyCacheSignature(key, 42, "job-b", exp, sig, now) {
		t.Error("signature accepted for another job")
	}
	if verifyCacheSignature(key, 42, "", exp, sig, now) {
		t.Error("signature accepted without a job")
	}
	if verifyCacheSignature(key, 42, "job-a", exp+1, sig, now) {
		t.Error("signature accepted for another expiry")
	}
	if verifyCacheSignature([]byte("other"), 42, "job-a", exp, sig, now) {
		t.Error("signature accepted under another key")
	}
	if verifyCacheSignature(key, 42, "job-a", exp, sig, now.Add(2*time.Hour)) {
		t.Error("expired signature accepted")
	}
	if verifyCacheSignature(key, 42, "job-a", exp, "zz", now) {
		t.Error("malformed signature accepted")
	}
}

func TestParseCacheKeys(t *testing.T) {
	got := parseCacheKeys(" npm-linux-abc , npm-linux-,, npm- ")
	want := []string{"npm-linux-abc", "npm-linux-", "npm-"}
	if len(got) != len(want) {
		t.Fatalf("keys = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("key %d = %q, want %q", i, got[i], want[i])
		}
	}
	if len(parseCacheKeys(" , ")) != 0 {
		t.Error("blank keys should parse to nothing")
	}
}

func TestParseContentRange(t *testing.T) {
	start, end, err := parseContentRange("bytes 1024-2047/*")
	if err != nil || start != 1024 || end != 2047 {
		t.Fatalf("got %d %d %v", start, end, err)
	}
	for _, bad := range []string{"", "1024-2047", "bytes x-y/*", "bytes 10-5/*", "bytes -1-5/*"} {
		if _, _, err := parseContentRange(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}

func TestPickCache(t *testing.T) {
	mainRef, featRef, otherRef, baseRef := "refs/heads/main", "refs/heads/feat", "refs/heads/other", "refs/heads/release"
	prRef := "refs/pull/7/head"
	// Newest first, the way the store lists them
	entries := []*db.ActionsCache{
		{ID: 1, Key: "npm-linux-zzz", Ref: otherRef},
		{ID: 2, Key: "npm-linux-abc", Ref: mainRef},
		{ID: 3, Key: "npm-linux-abc", Ref: featRef},
		{ID: 4, Key: "npm-linux-old", Ref: featRef},
		{ID: 5, Key: "npm-linux-abc", Ref: baseRef},
		{ID: 6, Key: "go-mod-abc", Ref: otherRef},
	}
	prefer := []string{featRef, mainRef}
	if got := pickCache(entries, "npm-linux-abc", true, prefer); got == nil || got.ID != 3 {
		t.Errorf("exact match should prefer the run ref, got %+v", got)
	}
	if got := pickCache(entries, "npm-linux-abc", true, []string{"refs/heads/none", mainRef}); got == nil || got.ID != 2 {
		t.Errorf("exact match should fall back to the default branch, got %+v", got)
	}
	if got := pickCache(entries, "npm-linux-", false, prefer); got == nil || got.ID != 3 {
		t.Errorf("prefix match should prefer the run ref and newest, got %+v", got)
	}
	if got := pickCache(entries, "npm-linux-", false, []string{"refs/heads/none", "refs/heads/nope"}); got != nil {
		t.Errorf("prefix match restored an entry of a foreign ref %+v", got)
	}
	if got := pickCache(entries, "npm-linux-zzz", true, prefer); got != nil {
		t.Errorf("exact match restored an entry of a foreign ref %+v", got)
	}
	if got := pickCache(entries, "go-mod-", false, []string{prRef, baseRef, mainRef}); got != nil {
		t.Errorf("pull request run restored an entry of a foreign ref %+v", got)
	}
	if got := pickCache(entries, "npm-linux-abc", true, []string{prRef, baseRef, mainRef}); got == nil || got.ID != 5 {
		t.Errorf("pull request run should prefer its base branch over the default, got %+v", got)
	}
	if got := pickCache(entries, "npm-linux-", false, []string{prRef, baseRef, mainRef}); got == nil || got.ID != 5 {
		t.Errorf("pull request prefix match should prefer its base branch, got %+v", got)
	}
	if got := pickCache(entries, "pip-", false, prefer); got != nil {
		t.Errorf("unrelated prefix matched %+v", got)
	}
	if got := pickCache(entries, "npm-linux", true, prefer); got != nil {
		t.Errorf("exact lookup matched a prefix %+v", got)
	}
}

func TestCachePreferredRefs(t *testing.T) {
	repo := &db.GitRepository{DefaultBranch: "main"}
	cases := []struct {
		run  *db.ActionsRun
		want []string
	}{
		{&db.ActionsRun{Event: "push", Ref: "refs/heads/feat", Payload: "{}"}, []string{"refs/heads/feat", "refs/heads/main"}},
		{&db.ActionsRun{Event: "push", Ref: "refs/heads/main", Payload: "{}"}, []string{"refs/heads/main"}},
		{&db.ActionsRun{Event: "push", Ref: "refs/tags/v1", Payload: `{"pull_request":{"base":{"ref":"release"}}}`}, []string{"refs/tags/v1", "refs/heads/main"}},
		{&db.ActionsRun{Event: "pull_request", Ref: "refs/pull/7/head", Payload: `{"pull_request":{"base":{"ref":"release"}}}`}, []string{"refs/pull/7/head", "refs/heads/release", "refs/heads/main"}},
		{&db.ActionsRun{Event: "pull_request", Ref: "refs/pull/8/head", Payload: `{"pull_request":{"base":{"ref":"main"}}}`}, []string{"refs/pull/8/head", "refs/heads/main"}},
	}
	for _, c := range cases {
		got := (&cacheScope{run: c.run, repo: repo}).preferredRefs()
		if !slices.Equal(got, c.want) {
			t.Errorf("%s %s refs = %v, want %v", c.run.Event, c.run.Ref, got, c.want)
		}
	}
}

func TestCacheAcceptsRuntimeToken(t *testing.T) {
	h := newResultsHarness(t)
	srv := httptest.NewServer(h.m.CacheHandler())
	t.Cleanup(srv.Close)
	token, err := h.m.runtimeToken(h.job.ID, h.run.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(bearer string) int {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/_apis/artifactcache/cache?keys=npm-abc&version=v1", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := lookup(token); got != http.StatusNoContent {
		t.Fatalf("runtime token miss answered %d, want 204", got)
	}
	if got := lookup("not-a-token"); got != http.StatusUnauthorized {
		t.Fatalf("bad token answered %d, want 401", got)
	}
}
