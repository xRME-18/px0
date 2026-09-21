package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const reviewAgentOutputLimit = 128 << 10

// askReadOnly runs the selected harness with a review prompt in a disposable
// worktree. The harness may inspect files and even attempt an edit, but the
// checkout is thrown away before the request returns; PR review never grants a
// coding agent write access to the revision the user is reviewing.
func (m *agentManager) askReadOnly(ctx context.Context, cwd, prompt string) (string, error) {
	if m == nil {
		return "", errors.New("review assistant is not available")
	}
	m.mu.Lock()
	args := append([]string(nil), m.args...)
	harness := m.selected
	m.mu.Unlock()
	if len(args) == 0 {
		return "", errAgentNone
	}
	if harness == "codex" {
		args = codexReadOnlyArgs(args)
	}
	for i := range args {
		args[i] = strings.ReplaceAll(args[i], "{prompt}", prompt)
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = cwd
	var stdout, stderr limitedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("%s review assistant: %s", harness, msg)
	}
	answer := strings.TrimSpace(stdout.String())
	if answer == "" {
		return "", fmt.Errorf("%s review assistant returned an empty answer", harness)
	}
	return answer, nil
}

func codexReadOnlyArgs(args []string) []string {
	// Review checkouts live under a temporary directory, which Codex does not
	// treat as a trusted repository by default.  The checkout is disposable and
	// the command is read-only, so bypass that interactive trust prompt.
	out := make([]string, 0, len(args)+1)
	trustedCheck := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--approve-for-me":
			// A read-only review must never route a write approval through the
			// harness, even though it runs in a disposable checkout.
			continue
		case "--sandbox":
			out = append(out, "--sandbox")
			if i+1 < len(args) {
				out = append(out, "read-only")
				i++
			}
			continue
		case "{prompt}":
			// Do not persist a Codex session for a one-shot review answer.
			if !trustedCheck {
				out = append(out, "--skip-git-repo-check")
				trustedCheck = true
			}
			out = append(out, "--ephemeral", args[i])
			continue
		}
		out = append(out, args[i])
	}
	return out
}

type limitedBuffer struct {
	b       bytes.Buffer
	limit   int
	trimmed bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit == 0 {
		b.limit = reviewAgentOutputLimit
	}
	if b.b.Len() < b.limit {
		n := b.limit - b.b.Len()
		if len(p) > n {
			_, _ = b.b.Write(p[:n])
			b.trimmed = true
		} else {
			_, _ = b.b.Write(p)
		}
	} else {
		b.trimmed = true
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	s := b.b.String()
	if b.trimmed {
		s += "\n[output truncated]"
	}
	return s
}

// disposableReviewWorktree gives an assistant the same repository context as
// the diff viewer while keeping all possible harness writes off the live PR
// checkout. It is a no-local clone rather than another linked worktree: a
// harness cannot use the checkout's .git file to mutate refs in the live
// repository. The clone has no remote configured and is deleted after use.
func disposableReviewWorktree(ctx context.Context, root string) (string, func(), error) {
	parent, err := os.MkdirTemp("", "px0-review-agent-")
	if err != nil {
		return "", nil, err
	}
	worktree := filepath.Join(parent, "checkout")
	// The PR workspace is intentionally a filtered/promisor clone. A local
	// no-local clone of one of those repositories asks upload-pack for objects
	// that are only available through the promisor remote and can fail with
	// "lazy fetching disabled". Prefer a fresh remote clone when possible, and
	// fall back to a materialized snapshot so review never depends on the source
	// repository's object-store shape.
	cloneErr := cloneReviewCheckout(ctx, root, worktree)
	if cloneErr != nil {
		if err := snapshotReviewCheckout(ctx, root, worktree); err != nil {
			os.RemoveAll(parent)
			return "", nil, fmt.Errorf("create review assistant checkout: %v; materialize snapshot: %w", cloneErr, err)
		}
	}
	// Removing the local origin is best-effort; the clone itself is disposable,
	// and this also prevents an accidental `git push` from targeting the user's
	// configured remote during a prompt-injected run.
	_, _ = commandOutput(ctx, worktree, "git", "remote", "remove", "origin")
	cleanup := func() {
		os.RemoveAll(parent)
	}
	return worktree, cleanup, nil
}

func cloneReviewCheckout(ctx context.Context, root, worktree string) error {
	remote := repoRemote(root)
	if remote == "" {
		return errors.New("source repository has no origin remote")
	}
	head, err := commandOutput(ctx, root, "git", "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("resolve source revision: %w", err)
	}
	if _, err := commandOutput(ctx, "", "git", "clone", "--no-tags", "--filter=blob:none", remote, worktree); err != nil {
		return fmt.Errorf("clone origin: %w", err)
	}
	if _, err := commandOutput(ctx, worktree, "git", "fetch", "--force", "origin", strings.TrimSpace(string(head))); err != nil {
		return fmt.Errorf("fetch source revision: %w", err)
	}
	if _, err := commandOutput(ctx, worktree, "git", "checkout", "--detach", strings.TrimSpace(string(head))); err != nil {
		return fmt.Errorf("checkout source revision: %w", err)
	}
	return nil
}

func snapshotReviewCheckout(ctx context.Context, root, worktree string) error {
	// Copy the already-materialized files instead of asking Git to resolve
	// missing promisor blobs. The resulting repository has one local snapshot
	// commit, enough for harnesses to inspect files and run read-only commands,
	// with no shared object store or remote.
	os.RemoveAll(worktree)
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		return err
	}
	if err := copyReviewTree(root, worktree); err != nil {
		return fmt.Errorf("copy source files: %w", err)
	}
	if err := os.RemoveAll(filepath.Join(worktree, ".git")); err != nil {
		return fmt.Errorf("remove copied git metadata: %w", err)
	}
	if _, err := commandOutput(ctx, worktree, "git", "init", "--quiet"); err != nil {
		return fmt.Errorf("initialize snapshot: %w", err)
	}
	if _, err := commandOutput(ctx, worktree, "git", "add", "--all"); err != nil {
		return fmt.Errorf("stage snapshot: %w", err)
	}
	if _, err := commandOutput(ctx, worktree, "git", "-c", "user.name=px0 review", "-c", "user.email=px0-review@localhost", "commit", "--quiet", "-m", "review snapshot"); err != nil {
		return fmt.Errorf("commit snapshot: %w", err)
	}
	return nil
}

func copyReviewTree(root, destination string) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git"+string(os.PathSeparator)) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(destination, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(dst, src); err != nil {
			_ = dst.Close()
			return err
		}
		return dst.Close()
	})
}

// Keep io imported in older Go toolchains where bytes.Buffer is optimized via
// io.Writer assertions in tests; this also documents the intended contract.
var _ io.Writer = (*limitedBuffer)(nil)
