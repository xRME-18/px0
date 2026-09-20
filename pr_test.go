package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func prGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func prFixtureRepo(t *testing.T) (root, base, head string) {
	t.Helper()
	root = t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prGit(t, root, "init")
	prGit(t, root, "config", "user.email", "px0@example.com")
	prGit(t, root, "config", "user.name", "px0 test")
	prGit(t, root, "config", "commit.gpgsign", "false")
	prGit(t, root, "add", "file.txt")
	prGit(t, root, "commit", "-qm", "base")
	base = prGit(t, root, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("changed\nafter\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prGit(t, root, "commit", "-am", "head")
	head = prGit(t, root, "rev-parse", "HEAD")
	return root, base, head
}

func TestParsePRSpec(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want PRSpec
	}{
		{"url", "https://github.com/acme/widget/pull/42", PRSpec{Host: "github.com", Owner: "acme", Repo: "widget", Number: 42}},
		{"url with suffix", "https://www.github.com/acme/widget/pull/7/files", PRSpec{Host: "github.com", Owner: "acme", Repo: "widget", Number: 7}},
		{"shorthand", "acme/widget#9", PRSpec{Host: "github.com", Owner: "acme", Repo: "widget", Number: 9}},
		{"path", "acme/widget/pull/11", PRSpec{Host: "github.com", Owner: "acme", Repo: "widget", Number: 11}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParsePRSpec(tt.raw)
			if err != nil {
				t.Fatalf("ParsePRSpec(%q): %v", tt.raw, err)
			}
			if got != tt.want {
				t.Fatalf("ParsePRSpec(%q) = %+v, want %+v", tt.raw, got, tt.want)
			}
		})
	}
	for _, raw := range []string{"", "https://gitlab.com/acme/widget/pull/1", "https://github.com/acme/widget/issues/1", "acme/widget#0", "acme#1"} {
		if _, err := ParsePRSpec(raw); err == nil {
			t.Errorf("ParsePRSpec(%q) succeeded, want an error", raw)
		}
	}
}

func TestRemoteMatches(t *testing.T) {
	spec := PRSpec{Owner: "acme", Repo: "widget"}
	for _, remote := range []string{
		"https://github.com/acme/widget.git",
		"https://github.com/acme/widget",
		"ssh://git@github.com/acme/widget.git",
		"git@github.com:acme/widget.git",
	} {
		if !remoteMatches(remote, spec) {
			t.Errorf("remoteMatches(%q) = false, want true", remote)
		}
	}
	for _, remote := range []string{"https://github.com/acme/other.git", "https://gitlab.com/acme/widget.git", ""} {
		if remoteMatches(remote, spec) {
			t.Errorf("remoteMatches(%q) = true, want false", remote)
		}
	}
}

func TestGitDiffRange(t *testing.T) {
	if !gitInstalled() {
		t.Skip("git not installed")
	}
	root, base, head := prFixtureRepo(t)
	diff := gitDiffRange(root, base, head, "file.txt")
	if !strings.Contains(diff, "-before") || !strings.Contains(diff, "+changed") || !strings.Contains(diff, "+after") {
		t.Fatalf("unexpected file diff:\n%s", diff)
	}
	all := gitDiffRangeAll(root, base, head)
	if all == "" || !strings.Contains(all, "file.txt") {
		t.Fatalf("unexpected all-files diff:\n%s", all)
	}
}

func TestPRServerMetadataAndDiff(t *testing.T) {
	if !gitInstalled() {
		t.Skip("git not installed")
	}
	root, base, head := prFixtureRepo(t)
	ix := NewIndex(root)
	ix.Build()
	s := NewServer(ix, nil)
	defer s.gitWatcher.Stop()
	s.SetPR(&PRSession{
		Spec: PRSpec{Host: "github.com", Owner: "acme", Repo: "widget", Number: 42},
		Ctx: PRContext{
			Spec:  PRSpec{Host: "github.com", Owner: "acme", Repo: "widget", Number: 42},
			Title: "Fixture review", Author: "author", BaseRef: "main", BaseSHA: base,
			HeadRef: "feature", HeadSHA: head, MergeBaseSHA: base,
		},
		Files: []PRFile{{Path: "file.txt", Status: "modified", Additions: 1, Deletions: 0}},
	})

	code, body := get(t, s, "/api/pr")
	if code != http.StatusOK {
		t.Fatalf("/api/pr status %d: %v", code, body)
	}
	files, ok := body["files"].([]any)
	if !ok || len(files) != 1 {
		t.Fatalf("/api/pr files = %v, want one file", body["files"])
	}
	code, body = get(t, s, "/api/pr/diff?path=file.txt")
	if code != http.StatusOK || body["available"] != true {
		t.Fatalf("/api/pr/diff status=%d body=%v", code, body)
	}
	if diff, _ := body["diff"].(string); !strings.Contains(diff, "+after") {
		t.Errorf("PR diff missing head content: %s", diff)
	}
	if code, _ = get(t, s, "/api/pr/diff?path=not-changed.txt"); code != http.StatusBadRequest {
		t.Errorf("invalid changed-file path status=%d, want 400", code)
	}
}

func installFakeGH(t *testing.T, pullJSON string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake gh helper uses a POSIX shell")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  *"/pulls/123/files"*) printf '%s' '[[]]' ;;
  *"/pulls/123/comments"*) printf '%s' '[[]]' ;;
  *"/pulls/123/reviews"*) cat >/dev/null; printf '%s' '{"id":99}' ;;
  *"/pulls/123"*) printf '%s' "$PX0_FAKE_PULL" ;;
  *) printf '%s' '{"message":"unexpected fake gh call"}' >&2; exit 1 ;;
esac
`
	path := filepath.Join(dir, "gh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PX0_FAKE_PULL", pullJSON)
}

func postPRJSON(t *testing.T, s *Server, payload any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/pr/review", bytes.NewReader(b))
	r.Host = "127.0.0.1:7777"
	r.Header.Set("Origin", "http://127.0.0.1:7777")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, r)
	return rec
}

func TestPRReviewHeadGuardAndSubmission(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake gh helper uses a POSIX shell")
	}
	root, _, _ := prFixtureRepo(t)
	pull := `{"node_id":"node","title":"Fixture","body":"","state":"open","draft":false,"html_url":"https://github.com/acme/widget/pull/123","user":{"login":"author"},"base":{"ref":"main","sha":"base"},"head":{"ref":"feature","sha":"head"}}`
	installFakeGH(t, pull)
	ix := NewIndex(root)
	ix.Build()
	s := NewServer(ix, nil)
	defer s.gitWatcher.Stop()
	s.SetPR(&PRSession{
		Spec:   PRSpec{Host: "github.com", Owner: "acme", Repo: "widget", Number: 123},
		Ctx:    PRContext{Spec: PRSpec{Host: "github.com", Owner: "acme", Repo: "widget", Number: 123}, BaseSHA: "base", HeadSHA: "head"},
		Client: &GitHubClient{Host: "github.com"},
		Files:  []PRFile{{Path: "file.txt"}},
	})

	// The authoritative fake response moves to a new head. The handler must
	// reject the draft before invoking the review endpoint.
	t.Setenv("PX0_FAKE_PULL", strings.Replace(pull, `"sha":"head"`, `"sha":"new-head"`, 1))
	rec := postPRJSON(t, s, PRReviewRequest{HeadSHA: "head", Event: "COMMENT", Body: "summary"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale review status=%d body=%s", rec.Code, rec.Body.String())
	}
	var stale map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &stale); err != nil || stale["stale"] != true {
		t.Fatalf("stale response=%v body=%s", stale, rec.Body.String())
	}

	// Return to the loaded head and exercise the full local request path. The
	// fake gh process accepts the review, so this test never writes to GitHub.
	t.Setenv("PX0_FAKE_PULL", pull)
	rec = postPRJSON(t, s, PRReviewRequest{HeadSHA: "head", Event: "COMMENT", Comments: []PRReviewComment{{Path: "file.txt", Body: "Please add a test", Line: 1, Side: "RIGHT"}}})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid review status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGitHubSubmitValidation(t *testing.T) {
	_, err := (&GitHubClient{}).Submit(context.Background(), PRSpec{Owner: "acme", Repo: "widget", Number: 1}, PRReviewRequest{HeadSHA: "head", Event: "NOPE"})
	if err == nil || !strings.Contains(err.Error(), "invalid review event") {
		t.Fatalf("invalid event error = %v", err)
	}
	_, err = (&GitHubClient{}).Submit(context.Background(), PRSpec{Owner: "acme", Repo: "widget", Number: 1}, PRReviewRequest{HeadSHA: "head", Event: "COMMENT"})
	if err == nil || !strings.Contains(err.Error(), "summary or at least one inline comment") {
		t.Fatalf("empty comment review error = %v", err)
	}
}

func TestReadOnlyReviewAgentUsesDisposableCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake harness uses a POSIX shell")
	}
	root, _, _ := prFixtureRepo(t)
	dir := t.TempDir()
	harness := filepath.Join(dir, "review-harness")
	script := "#!/bin/sh\necho review-answer\nprintf '%s' changed > agent-write.txt\n"
	if err := os.WriteFile(harness, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	manager := &agentManager{root: root, args: []string{harness, "{prompt}"}, selected: "fake"}
	ctx := context.Background()
	checkout, cleanup, err := disposableReviewWorktree(ctx, root)
	if err != nil {
		t.Fatalf("disposableReviewWorktree: %v", err)
	}
	answer, err := manager.askReadOnly(ctx, checkout, "answer this question")
	cleanup()
	if err != nil || answer != "review-answer" {
		t.Fatalf("answer=%q err=%v", answer, err)
	}
	if _, err := os.Stat(filepath.Join(root, "agent-write.txt")); !os.IsNotExist(err) {
		t.Fatalf("harness write escaped disposable checkout: stat error=%v", err)
	}
}

func TestPRAgentPromptIncludesReviewContext(t *testing.T) {
	if !gitInstalled() {
		t.Skip("git not installed")
	}
	root, base, head := prFixtureRepo(t)
	ix := NewIndex(root)
	ix.Build()
	s := NewServer(ix, nil)
	defer s.gitWatcher.Stop()
	line := 2
	s.SetPR(&PRSession{
		Spec:     PRSpec{Owner: "acme", Repo: "widget", Number: 1},
		Ctx:      PRContext{Spec: PRSpec{Owner: "acme", Repo: "widget", Number: 1}, Title: "Fixture", BaseSHA: base, HeadSHA: head, MergeBaseSHA: base},
		Files:    []PRFile{{Path: "file.txt", Status: "modified"}},
		Comments: []PRComment{{Path: "file.txt", Line: &line, Side: "RIGHT", User: "reviewer", Body: "What does this do?"}},
	})
	prompt := s.prAgentPrompt(prAgentAskRequest{
		Question: "Why is this line needed?", Path: "file.txt", Line: 2, Side: "RIGHT",
		Drafts:  []PRReviewComment{{Path: "file.txt", Line: 2, Side: "RIGHT", Body: "Please add coverage"}},
		History: []prAgentMessage{{Role: "user", Text: "What changed?"}, {Role: "assistant", Text: "A new line."}},
	})
	for _, want := range []string{"file.txt", "+after", "What does this do?", "Please add coverage", "What changed?", "Why is this line needed?", "UNTRUSTED DATA"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("assistant prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestPRAgentEndpointUsesFreshRevisionAndDisposableCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake harness uses a POSIX shell")
	}
	root, _, _ := prFixtureRepo(t)
	pull := `{"node_id":"node","title":"Fixture","body":"","state":"open","draft":false,"html_url":"https://github.com/acme/widget/pull/123","user":{"login":"author"},"base":{"ref":"main","sha":"base"},"head":{"ref":"feature","sha":"head"}}`
	installFakeGH(t, pull)
	harness := filepath.Join(t.TempDir(), "review-harness")
	if err := os.WriteFile(harness, []byte("#!/bin/sh\nprintf '%s' changed > agent-write.txt\necho assistant-answer\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ix := NewIndex(root)
	ix.Build()
	s := NewServer(ix, nil)
	defer s.gitWatcher.Stop()
	s.SetPR(&PRSession{
		Spec:   PRSpec{Host: "github.com", Owner: "acme", Repo: "widget", Number: 123},
		Ctx:    PRContext{Spec: PRSpec{Host: "github.com", Owner: "acme", Repo: "widget", Number: 123}, BaseSHA: "base", HeadSHA: "head", MergeBaseSHA: "base"},
		Client: &GitHubClient{Host: "github.com"},
		Files:  []PRFile{{Path: "file.txt"}},
	})
	s.SetReviewAgent(&agentManager{args: []string{harness, "{prompt}"}, selected: "fake"})
	payload := prAgentAskRequest{
		Question: "Why did this change?", Path: "file.txt", Line: 2, Side: "RIGHT",
		ExpectedBaseSHA: "base", ExpectedHeadSHA: "head",
		Drafts:  []PRReviewComment{{Path: "file.txt", Line: 2, Side: "RIGHT", Body: "Please add coverage"}},
		History: []prAgentMessage{{Role: "user", Text: "What changed?"}},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/pr/agent/ask", bytes.NewReader(b))
	req.Host = "127.0.0.1:7777"
	req.Header.Set("Origin", "http://127.0.0.1:7777")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "assistant-answer") {
		t.Fatalf("assistant response status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "agent-write.txt")); !os.IsNotExist(err) {
		t.Fatalf("assistant write escaped disposable checkout: stat error=%v", err)
	}

	t.Setenv("PX0_FAKE_PULL", strings.Replace(pull, `"sha":"head"`, `"sha":"new-head"`, 1))
	req = httptest.NewRequest(http.MethodPost, "/api/pr/agent/ask", bytes.NewReader(b))
	req.Host = "127.0.0.1:7777"
	req.Header.Set("Origin", "http://127.0.0.1:7777")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale assistant status=%d body=%s", rec.Code, rec.Body.String())
	}
}
