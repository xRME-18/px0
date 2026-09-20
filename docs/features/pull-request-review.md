# GitHub Pull-request Review

PR mode turns px0 into a small review station for a GitHub pull request. It is
designed for the moment after an agent or teammate opens a PR, when the useful
work is reading the exact patch, asking precise questions on lines, and sending
one coherent review without opening a heavyweight IDE.

## Start a review

The GitHub CLI must be installed and authenticated (`gh auth status`). Start
with either the explicit flag or the positional shorthand:

```bash
px0 -pr https://github.com/ORG/REPO/pull/123
px0 ORG/REPO#123
```

px0 loads the PR metadata and file list through `gh api`, then prepares a
temporary filtered clone and detached worktree at the PR head. The caller's
checkout is never used as the object store, so fetching the PR ref cannot
change its refs or worktree administration. The temporary clone and worktree
are removed when px0 exits.
The server indexes that checkout normally, so file search, symbols, and LSP
navigation can still be used while the review surface stays read-only.

## Review loop

1. Read the PR title, author, base/head refs, and abbreviated head SHA in the header.
2. Select a changed file. The diff is generated locally from the merge base to the exact head, with GitHub's patch as a fallback for binary or very large files.
3. Cycle the context control in the diff header through three lines, 80 lines, and a bounded all-context view when the default hunk does not show enough of the surrounding code. Return to three lines to keep very large files readable.
4. Click `+` on a diff row, write a comment, and choose `Add draft comment`. Drafts are local browser state keyed by repository, PR number, and head SHA; leaving the page does not publish them.
5. Use the changed-file list to move through the patch. Opening a file marks it viewed and the navigator keeps a `viewed / total` progress count. Existing GitHub inline comments appear beside their matching path, line, and side.
6. Open `Ask agent` when a change needs explanation. Choose any installed harness, ask a question, and the assistant receives the active diff, all existing GitHub comments, and your local draft comments. Answers are returned as plain text and the conversation is kept locally for this head SHA.
7. Select `Submit review`, optionally add a summary, and choose `Comment`, `Approve`, or `Request changes`. The dialog shows the number of inline drafts before anything is sent.

The assistant is read-only from the reviewer's point of view. Each request gets
its own no-local disposable Git clone with no configured remote; even if a
harness attempts an edit, the temporary checkout is removed before the answer
returns. The live PR checkout and the user's working tree are never passed to
the assistant for mutation. This is process/workspace isolation, not a kernel
sandbox: a selected harness may still make network calls or change its own
user-level configuration, so use a trusted local harness and review untrusted
PR content as data rather than instructions.

## Stale-head guard

The submit path is deliberately guarded. The server re-fetches the PR
immediately before calling GitHub and compares the browser's base/head SHA pair
and the session's loaded pair with the current revision. A changed base or head
returns HTTP 409 and no review is published. Restart px0 to inspect the new
revision and create fresh drafts. The same check applies to a review assembled
while the assistant was answering a question.

## What is sent to GitHub

The browser sends one JSON request to `/api/pr/review` containing the immutable
head SHA, review event, summary, and inline comments. The Go server validates
that every path is one of the changed PR files, every line range has a valid
`LEFT` or `RIGHT` side, and no more than 100 comments are submitted. It then
uses `gh api --method POST .../reviews` with GitHub's `commit_id` field. After
success it refreshes the visible comment threads.

Draft comments, assistant questions, answers, and viewed-file state are never
sent to a remote px0 service; they are kept in the browser's `localStorage`.
Existing comments are fetched from GitHub when the session starts. px0 does not
create a branch, commit changes, or modify the repository checkout.

`Refresh` rechecks the base/head pair and also reloads changed-file metadata and
inline comments when the revision is unchanged, so a second reviewer can add a
thread without requiring a restart. If the revision is stale, px0 keeps the
loaded review state intact and asks you to restart against the new head.

## API surface

PR mode adds these endpoints used by the browser:

| Endpoint | Method | Purpose |
| --- | --- | --- |
| `/api/pr` | `GET` | Immutable PR context, changed files, and existing inline comments |
| `/api/pr/diff?path=...&context=...` | `GET` | Local merge-base-to-head diff for one changed file; context is bounded to 0–1000 lines |
| `/api/pr/refresh` | `POST` | Check the current base/head pair and refresh files/comments when unchanged |
| `/api/pr/review` | `POST` | Validate and publish one guarded GitHub review |
| `/api/pr/agent/harnesses` | `GET` | List installed read-only assistant harnesses and models |
| `/api/pr/agent/select` | `POST` | Select and remember a local assistant harness |
| `/api/pr/agent/ask` | `POST` | Answer a review question using diff and comment context in a disposable worktree |

Mutating endpoints retain px0's same-origin POST guard. The API intentionally
does not expose a general GitHub token or arbitrary GitHub API proxy.
