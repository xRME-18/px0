package main

// Pull-request review support.  The ordinary px0 mode is deliberately a
// working-tree reader.  PR mode keeps that mode intact and gives the server a
// stable, immutable revision to review: repository + pull request number +
// base/head SHAs.  GitHub is used for identity and review writes; local Git is
// used for blobs, diffs, search, and LSP navigation.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxPRDiffBytes = 4 << 20

type PRSpec struct {
	Host   string `json:"host"`
	Owner  string `json:"owner"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

func (s PRSpec) FullName() string { return s.Owner + "/" + s.Repo }

type PRContext struct {
	Spec         PRSpec    `json:"spec"`
	NodeID       string    `json:"nodeId"`
	Title        string    `json:"title"`
	Body         string    `json:"body"`
	Author       string    `json:"author"`
	State        string    `json:"state"`
	Draft        bool      `json:"draft"`
	BaseRef      string    `json:"baseRef"`
	BaseSHA      string    `json:"baseSha"`
	HeadRef      string    `json:"headRef"`
	HeadSHA      string    `json:"headSha"`
	MergeBaseSHA string    `json:"mergeBaseSha"`
	HTMLURL      string    `json:"htmlUrl"`
	LoadedAt     time.Time `json:"loadedAt"`
}

type PRFile struct {
	Path         string `json:"path"`
	Status       string `json:"status"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	Changes      int    `json:"changes"`
	PreviousPath string `json:"previousPath,omitempty"`
	Patch        string `json:"patch,omitempty"`
	Viewed       bool   `json:"viewed"`
	CommentCount int    `json:"commentCount,omitempty"`
}

type PRComment struct {
	ID           int64     `json:"id"`
	Body         string    `json:"body"`
	Path         string    `json:"path"`
	Line         *int      `json:"line,omitempty"`
	Side         string    `json:"side,omitempty"`
	StartLine    *int      `json:"startLine,omitempty"`
	StartSide    string    `json:"startSide,omitempty"`
	OriginalLine *int      `json:"originalLine,omitempty"`
	OriginalSide string    `json:"originalSide,omitempty"`
	InReplyTo    int64     `json:"inReplyTo,omitempty"`
	User         string    `json:"user"`
	CreatedAt    time.Time `json:"createdAt"`
	HTMLURL      string    `json:"htmlUrl"`
	DiffHunk     string    `json:"diffHunk,omitempty"`
	Outdated     bool      `json:"outdated"`
}

type PRReviewComment struct {
	Path      string `json:"path"`
	Body      string `json:"body"`
	Line      int    `json:"line"`
	Side      string `json:"side"`
	StartLine int    `json:"start_line,omitempty"`
	StartSide string `json:"start_side,omitempty"`
}

type PRReviewRequest struct {
	BaseSHA  string            `json:"baseSha,omitempty"`
	HeadSHA  string            `json:"headSha"`
	Event    string            `json:"event"`
	Body     string            `json:"body"`
	Comments []PRReviewComment `json:"comments"`
}

type githubPull struct {
	NodeID  string `json:"node_id"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	State   string `json:"state"`
	Draft   bool   `json:"draft"`
	HTMLURL string `json:"html_url"`
	User    struct {
		Login string `json:"login"`
	} `json:"user"`
	Base struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
	Head struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
}

type githubFile struct {
	Filename         string `json:"filename"`
	Status           string `json:"status"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Changes          int    `json:"changes"`
	PreviousFilename string `json:"previous_filename"`
	Patch            string `json:"patch"`
}

type githubComment struct {
	ID           int64  `json:"id"`
	Body         string `json:"body"`
	Path         string `json:"path"`
	Line         *int   `json:"line"`
	Side         string `json:"side"`
	StartLine    *int   `json:"start_line"`
	StartSide    string `json:"start_side"`
	OriginalLine *int   `json:"original_line"`
	OriginalSide string `json:"original_side"`
	InReplyTo    int64  `json:"in_reply_to_id"`
	User         struct {
		Login string `json:"login"`
	} `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	HTMLURL   string    `json:"html_url"`
	DiffHunk  string    `json:"diff_hunk"`
	Position  *int      `json:"position"`
	Outdated  bool      `json:"outdated"`
}

type GitHubClient struct {
	Host string
}

var prURLPattern = regexp.MustCompile(`^/(?:([^/]+)/([^/]+)/)?pull/(\d+)(?:/.*)?$`)

// ParsePRSpec accepts a normal GitHub PR URL, owner/repo#123, or
// owner/repo/pull/123.  Restricting the accepted URL shape keeps every value
// passed to gh api and git argument lists derived from validated components.
func ParsePRSpec(raw string) (PRSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return PRSpec{}, errors.New("empty pull request reference")
	}
	if !strings.Contains(raw, "://") {
		if i := strings.LastIndex(raw, "#"); i > 0 {
			parts := strings.Split(raw[:i], "/")
			n, err := strconv.Atoi(raw[i+1:])
			if len(parts) == 2 && n > 0 && err == nil {
				return PRSpec{Host: "github.com", Owner: parts[0], Repo: parts[1], Number: n}, nil
			}
		}
		raw = "https://github.com/" + strings.TrimPrefix(raw, "/")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return PRSpec{}, fmt.Errorf("invalid pull request URL %q", raw)
	}
	host := strings.ToLower(u.Hostname())
	if host != "github.com" && host != "www.github.com" {
		return PRSpec{}, fmt.Errorf("only github.com pull requests are supported (got %s)", host)
	}
	m := prURLPattern.FindStringSubmatch(u.Path)
	if m == nil || m[1] == "" || m[2] == "" {
		return PRSpec{}, fmt.Errorf("expected https://github.com/OWNER/REPO/pull/NUMBER, got %q", raw)
	}
	n, err := strconv.Atoi(m[3])
	if err != nil || n <= 0 {
		return PRSpec{}, fmt.Errorf("invalid pull request number in %q", raw)
	}
	return PRSpec{Host: "github.com", Owner: m[1], Repo: m[2], Number: n}, nil
}

func (c *GitHubClient) endpoint(spec PRSpec, suffix string) string {
	return fmt.Sprintf("repos/%s/%s/pulls/%d%s", spec.Owner, spec.Repo, spec.Number, suffix)
}

func runGH(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", append([]string{"api", "--header", "Accept: application/vnd.github+json", "--header", "X-GitHub-Api-Version: 2022-11-28"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("gh api: %s", msg)
	}
	return out, nil
}

func ghJSON(ctx context.Context, out any, args ...string) error {
	b, err := runGH(ctx, args...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("gh api returned invalid JSON: %w", err)
	}
	return nil
}

func ghPages[T any](ctx context.Context, out *[]T, args ...string) error {
	args = append([]string{"--paginate", "--slurp"}, args...)
	var pages [][]T
	if err := ghJSON(ctx, &pages, args...); err != nil {
		return err
	}
	for _, page := range pages {
		*out = append(*out, page...)
	}
	return nil
}

func (c *GitHubClient) Load(ctx context.Context, spec PRSpec) (PRContext, error) {
	var p githubPull
	if err := ghJSON(ctx, &p, c.endpoint(spec, "")); err != nil {
		return PRContext{}, err
	}
	if p.Head.SHA == "" || p.Base.SHA == "" {
		return PRContext{}, errors.New("GitHub returned a pull request without base/head SHAs")
	}
	return PRContext{
		Spec: spec, NodeID: p.NodeID, Title: p.Title, Body: p.Body,
		Author: p.User.Login, State: p.State, Draft: p.Draft,
		BaseRef: p.Base.Ref, BaseSHA: p.Base.SHA, HeadRef: p.Head.Ref,
		HeadSHA: p.Head.SHA, HTMLURL: p.HTMLURL, LoadedAt: time.Now(),
	}, nil
}

func (c *GitHubClient) Files(ctx context.Context, spec PRSpec) ([]PRFile, error) {
	var files []githubFile
	if err := ghPages(ctx, &files, c.endpoint(spec, "/files?per_page=100")); err != nil {
		return nil, err
	}
	out := make([]PRFile, 0, len(files))
	for _, f := range files {
		out = append(out, PRFile{Path: f.Filename, Status: f.Status, Additions: f.Additions,
			Deletions: f.Deletions, Changes: f.Changes, PreviousPath: f.PreviousFilename, Patch: f.Patch})
	}
	return out, nil
}

func (c *GitHubClient) Comments(ctx context.Context, spec PRSpec) ([]PRComment, error) {
	var comments []githubComment
	if err := ghPages(ctx, &comments, c.endpoint(spec, "/comments?per_page=100")); err != nil {
		return nil, err
	}
	out := make([]PRComment, 0, len(comments))
	for _, c := range comments {
		out = append(out, PRComment{ID: c.ID, Body: c.Body, Path: c.Path, Line: c.Line,
			Side: c.Side, StartLine: c.StartLine, StartSide: c.StartSide,
			OriginalLine: c.OriginalLine, OriginalSide: c.OriginalSide,
			InReplyTo: c.InReplyTo, User: c.User.Login, CreatedAt: c.CreatedAt,
			HTMLURL: c.HTMLURL, DiffHunk: c.DiffHunk, Outdated: c.Outdated})
	}
	return out, nil
}

func (c *GitHubClient) Submit(ctx context.Context, spec PRSpec, req PRReviewRequest) (map[string]any, error) {
	if req.Event != "" && req.Event != "COMMENT" && req.Event != "APPROVE" && req.Event != "REQUEST_CHANGES" {
		return nil, fmt.Errorf("invalid review event %q", req.Event)
	}
	if req.HeadSHA == "" {
		return nil, errors.New("review head SHA is required")
	}
	if req.Event != "APPROVE" && strings.TrimSpace(req.Body) == "" && len(req.Comments) == 0 {
		return nil, errors.New("add a summary or at least one inline comment")
	}
	payload := struct {
		CommitID string            `json:"commit_id"`
		Body     string            `json:"body,omitempty"`
		Event    string            `json:"event,omitempty"`
		Comments []PRReviewComment `json:"comments,omitempty"`
	}{CommitID: req.HeadSHA, Body: req.Body, Event: req.Event, Comments: req.Comments}
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	args := []string{"--method", "POST", c.endpoint(spec, "/reviews"), "--input", "-"}
	cmd := exec.CommandContext(ctx, "gh", append([]string{"api", "--header", "Accept: application/vnd.github+json", "--header", "X-GitHub-Api-Version: 2022-11-28"}, args...)...)
	cmd.Stdin = bytes.NewReader(b)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("submit review: %s", msg)
	}
	var result map[string]any
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("GitHub returned invalid review JSON: %w", err)
	}
	return result, nil
}

type PRSession struct {
	Spec     PRSpec
	Ctx      PRContext
	Client   *GitHubClient
	Files    []PRFile
	Comments []PRComment
}

func LoadPRSession(ctx context.Context, spec PRSpec) (*PRSession, error) {
	client := &GitHubClient{Host: spec.Host}
	p, err := client.Load(ctx, spec)
	if err != nil {
		return nil, err
	}
	files, err := client.Files(ctx, spec)
	if err != nil {
		return nil, err
	}
	comments, err := client.Comments(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &PRSession{Spec: spec, Ctx: p, Client: client, Files: files, Comments: comments}, nil
}

func (p *PRSession) Refresh(ctx context.Context) error {
	next, err := p.Client.Load(ctx, p.Spec)
	if err != nil {
		return err
	}
	p.Ctx = next
	return nil
}

type PRWorkspace struct {
	Root    string
	cleanup func()
}

func commandOutput(ctx context.Context, dir string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), msg)
	}
	return out, nil
}

func repoRemote(root string) string {
	out, err := commandOutput(context.Background(), root, "git", "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func remoteMatches(remote string, spec PRSpec) bool {
	remote = strings.TrimSuffix(strings.TrimSpace(remote), ".git")
	remote = strings.TrimSuffix(remote, "/")
	if strings.HasPrefix(remote, "git@github.com:") {
		return strings.TrimPrefix(remote, "git@github.com:") == spec.FullName()
	}
	u, err := url.Parse(remote)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return (host == "github.com" || host == "www.github.com") && strings.Trim(u.Path, "/") == spec.FullName()
}

func preparePRWorkspace(ctx context.Context, _ string, session *PRSession) (PRWorkspace, error) {
	spec, p := session.Spec, session.Ctx
	// Always clone into a disposable object store.  Fetching a PR ref and
	// registering a worktree mutate Git metadata even when the caller's checkout
	// already points at the same repository; PR review must never change that
	// checkout's refs or worktree administration.
	cloneParent, err := os.MkdirTemp("", "px0-pr-clone-")
	if err != nil {
		return PRWorkspace{}, err
	}
	repoRoot := filepath.Join(cloneParent, "repo")
	cmd := exec.CommandContext(ctx, "gh", "repo", "clone", spec.FullName(), repoRoot, "--", "--filter=blob:none")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		os.RemoveAll(cloneParent)
		return PRWorkspace{}, fmt.Errorf("clone %s: %s", spec.FullName(), msg)
	}
	// Any failure before the returned workspace owns cleanup must remove a
	// temporary clone as well. Otherwise a bad fetch, cancelled context, or
	// failed worktree creation leaves a full repository under the system temp
	// directory for every attempted review.
	worktreeParent := ""
	worktree := ""
	worktreeAdded := false
	cleanupOnError := true
	defer func() {
		if !cleanupOnError {
			return
		}
		if worktreeAdded {
			_, _ = commandOutput(context.Background(), repoRoot, "git", "worktree", "remove", "--force", worktree)
		}
		if worktreeParent != "" {
			os.RemoveAll(worktreeParent)
		}
		os.RemoveAll(cloneParent)
	}()

	if _, err := commandOutput(ctx, repoRoot, "git", "fetch", "--force", "origin",
		fmt.Sprintf("+refs/pull/%d/head:refs/remotes/origin/px0-pr-%d", spec.Number, spec.Number)); err != nil {
		return PRWorkspace{}, fmt.Errorf("fetch pull request head: %w", err)
	}
	if _, err := commandOutput(ctx, repoRoot, "git", "fetch", "--force", "origin", p.BaseSHA); err != nil {
		// Some remotes reject fetching an object by SHA even though the PR head
		// fetch already contains the base.  The later merge-base call will give a
		// precise error if it is genuinely unavailable.
		_ = err
	}

	parent, err := os.MkdirTemp("", "px0-pr-worktree-")
	if err != nil {
		return PRWorkspace{}, err
	}
	worktreeParent = parent
	worktree = filepath.Join(parent, "checkout")
	ref := fmt.Sprintf("refs/remotes/origin/px0-pr-%d", spec.Number)
	if _, err := commandOutput(ctx, repoRoot, "git", "worktree", "add", "--detach", worktree, ref); err != nil {
		return PRWorkspace{}, fmt.Errorf("create pull request worktree: %w", err)
	}
	worktreeAdded = true
	mergeBase := p.BaseSHA
	if out, err := commandOutput(ctx, worktree, "git", "merge-base", p.BaseSHA, p.HeadSHA); err == nil {
		mergeBase = strings.TrimSpace(string(out))
	}
	session.Ctx.MergeBaseSHA = mergeBase

	cleanupOnError = false
	return PRWorkspace{Root: worktree, cleanup: func() {
		_, _ = commandOutput(context.Background(), repoRoot, "git", "worktree", "remove", "--force", worktree)
		os.RemoveAll(parent)
		os.RemoveAll(cloneParent)
	}}, nil
}

func (w PRWorkspace) Close() {
	if w.cleanup != nil {
		w.cleanup()
	}
}

func gitDiffRangeContext(root, base, head, relpath string, contextLines int) string {
	if !gitAvailable(root) || base == "" || head == "" {
		return ""
	}
	if contextLines < 0 {
		contextLines = 0
	}
	if contextLines > 1000 {
		contextLines = 1000
	}
	out, err := exec.Command("git", "-C", root, "diff", "--no-color", "--find-renames", fmt.Sprintf("-U%d", contextLines), base+"..."+head, "--", relpath).Output()
	if err != nil {
		return ""
	}
	return truncatePRDiff(string(out))
}

func truncatePRDiff(diff string) string {
	if len(diff) <= maxPRDiffBytes {
		return diff
	}
	return diff[:maxPRDiffBytes] + "\n[diff truncated by px0]\n"
}

func gitDiffRange(root, base, head, relpath string) string {
	return gitDiffRangeContext(root, base, head, relpath, 3)
}

func gitDiffRangeAll(root, base, head string) string {
	if !gitAvailable(root) || base == "" || head == "" {
		return ""
	}
	out, err := exec.Command("git", "-C", root, "diff", "--no-color", "--find-renames", base+"..."+head).Output()
	if err != nil {
		return ""
	}
	return string(out)
}
