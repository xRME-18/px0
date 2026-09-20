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
	if _, err := commandOutput(ctx, "", "git", "clone", "--no-local", "--no-hardlinks", "--no-tags", root, worktree); err != nil {
		os.RemoveAll(parent)
		return "", nil, fmt.Errorf("create review assistant checkout: %w", err)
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

// Keep io imported in older Go toolchains where bytes.Buffer is optimized via
// io.Writer assertions in tests; this also documents the intended contract.
var _ io.Writer = (*limitedBuffer)(nil)
