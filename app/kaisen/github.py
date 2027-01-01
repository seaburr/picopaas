"""GitHub push via the Git Data API. The token is only ever sent as an Authorization header."""
import base64
import json
import re
from dataclasses import dataclass, field
from typing import Protocol

import httpx

REPO_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")


class GitHubError(Exception):
    """Plain-language message, safe to show (callers still redact secrets). `code` is a stable machine-readable
    reason the UI can branch on; `status` is the GitHub HTTP status when there was one."""

    def __init__(self, message: str, code: str = "github_error", status: int | None = None, url: str | None = None):
        super().__init__(message)
        self.code = code
        self.status = status
        self.url = url  # the commit, for EDITED_OUTSIDE


EDITED_OUTSIDE = "edited_outside"
CHECK_PATIENCE_S = 5  # per request, while a person waits for their run to start
# Every commit of Kaisen's ends with these two lines. Once somebody adds to or changes the commit, they no longer fit its files.
_MARK = re.compile(r"^Kaisen-Build: (\d+)\nKaisen-Tree: (\S+)$", re.M)


def _marks(message: str) -> list[tuple[str, str]]:
    return _MARK.findall(message.replace("\r\n", "\n"))


def is_ours(message: str, tree: str, build: int) -> bool:
    """Whether a commit is one that this build pushed, unchanged. Commits from before the marks have only "Kaisen: <name>"."""
    if marks := _marks(message):
        return marks[-1] == (str(build), tree)
    return message.startswith("Kaisen: ") and "\n" not in message.strip()


def target_branch(slug: str, branch: str | None) -> str:
    return branch or f"kaisen/{slug}"


def branch_url(repo: str, branch: str) -> str:
    return f"https://github.com/{repo}/tree/{branch}"


def _edited(repo: str, branch: str, sha: str) -> GitHubError:
    return GitHubError(f"The code on the branch {branch} was changed outside Kaisen, and Kaisen's next push would "
                       "undo those changes.", EDITED_OUTSIDE, url=f"https://github.com/{repo}/commit/{sha}")


@dataclass
class PushResult:
    branch: str
    commit_sha: str
    url: str
    pr_url: str | None = None
    seeded: bool = False
    skipped: list = field(default_factory=list)  # paths left out of the push (set by pushing.push_files)


class GitHubClient(Protocol):
    def check_repo(self, repo: str) -> str: ...
    def push(self, repo: str, files: list[tuple[str, str | bytes]], slug: str, branch: str | None,
             message: str, open_pr: bool, build: int, known: bool) -> PushResult: ...
    def check_outside(self, repo: str, slug: str, branch: str | None, build: int) -> None: ...
    def free_branch(self, repo: str, slug: str, branch: str | None) -> str: ...


def _github_message(body: str) -> str:
    try:
        m = json.loads(body).get("message")
        return str(m)[:200] if m else ""
    except (ValueError, AttributeError):
        return ""


def _plain(status: int, body: str, headers=None) -> tuple[str, str]:
    """(message, code) for a GitHub error response."""
    gh = _github_message(body)
    low = gh.lower()
    remaining = (headers or {}).get("x-ratelimit-remaining")
    if status == 401:
        return "GitHub rejected the token (401). It may be expired or revoked: make a new token and save it under Output.", "token_invalid"
    if status == 429 or (status == 403 and (remaining == "0" or "rate limit" in low or "abuse" in low)):
        return "GitHub rate limit reached. Wait a few minutes and press Push again.", "rate_limited"
    if status == 403:
        return ("GitHub refused the request (403): the token lacks write access to this repo. A fine-grained token needs "
                "Contents: Read and write on it" + (f" (GitHub says: {gh})" if gh else "") + "."), "no_permission"
    if status == 404:
        return ("Not found (404): the repo name is wrong, or the token can't see it. For a private repo the token must be "
                "granted access to that repo."), "not_found"
    if status == 409 and "empty" in low:
        return "The repository is empty and GitHub would not accept the first commit.", "empty_repo"
    if status in (409, 422) and ("fast forward" in low or "fast-forward" in low or "not a fast" in low):
        return ("The branch changed on GitHub since Kaisen last pushed (not a fast-forward). Use a different branch under "
                "Output, or delete that branch on GitHub."), "non_fast_forward"
    if status == 422 and ("protected" in low or "required status" in low):
        return "The branch is protected, so Kaisen can't push to it. Pick a branch name that isn't protected.", "protected_branch"
    if status == 413 or (status == 422 and "too large" in low):
        return "GitHub refused a file because it is too large.", "too_large"
    if status >= 500:
        return f"GitHub had a problem ({status}). Try again in a minute.", "github_down"
    return f"GitHub error {status}" + (f": {gh}" if gh else f": {body[:200]}"), "github_error"


class RealGitHub:
    def __init__(self, token: str, base_url: str = "https://api.github.com", transport=None):
        self.http = httpx.Client(
            base_url=base_url, timeout=30, transport=transport,
            headers={"Authorization": f"Bearer {token}", "Accept": "application/vnd.github+json",
                     "X-GitHub-Api-Version": "2022-11-28", "User-Agent": "picopaas-kaisen"},
        )

    def _req(self, method, path, ok_missing=False, **kw):
        try:
            r = self.http.request(method, path, **kw)
        except httpx.TimeoutException:
            raise GitHubError("GitHub took too long to answer. Try again in a minute.", "timeout") from None
        except httpx.HTTPError:
            raise GitHubError("Could not reach GitHub.", "unreachable") from None
        if ok_missing and r.status_code in (404, 409):
            return None
        if r.status_code >= 400:
            msg, code = _plain(r.status_code, r.text, r.headers)
            raise GitHubError(msg, code, r.status_code)
        try:
            return r.json()
        except ValueError:
            raise GitHubError("GitHub sent a reply Kaisen couldn't read. Try again in a minute.", "bad_reply") from None

    def _repo(self, repo: str) -> dict:
        if not REPO_RE.match(repo):
            raise GitHubError("Repo must look like owner/name", "bad_repo")
        return self._req("GET", f"/repos/{repo}")

    def check_repo(self, repo: str) -> str:
        info = self._repo(repo)
        if not (info.get("permissions") or {}).get("push"):
            raise GitHubError(f"Token can read {repo} but has no push permission", "no_permission")
        return f"OK: can push to {repo}"

    def _ref(self, repo, branch):
        r = self._req("GET", f"/repos/{repo}/git/ref/heads/{branch}", ok_missing=True)
        return r["object"]["sha"] if r else None

    def _commit(self, repo, sha) -> tuple[str, str]:
        c = self._req("GET", f"/repos/{repo}/git/commits/{sha}")
        return c.get("message") or "", c["tree"]["sha"]

    def _tree_unless_edited(self, repo, target, target_sha, base, base_sha, build, known) -> str:
        """The files of the commit to build on. Raises EDITED_OUTSIDE if there are changes that a push would undo. `known`: this
        build has pushed to the branch before. A branch of somebody's own may have other commits until then: theirs stay."""
        message, tree = self._commit(repo, target_sha or base_sha)
        mirror = target.startswith("kaisen/")
        if target_sha:
            if (known or mirror) and not is_ours(message, tree, build):
                raise _edited(repo, target, target_sha)
        elif known and mirror:  # merged and deleted: a new one from here would undo what came after the merge
            for c in self._req("GET", f"/repos/{repo}/commits", params={"sha": base, "per_page": 100}):
                pushed = [t for n, t in _marks(c["commit"]["message"]) if n == str(build)]
                if pushed:
                    if pushed[-1] != tree:
                        raise _edited(repo, base, base_sha)
                    break
        return tree

    def check_outside(self, repo, slug, branch, build) -> None:
        """Raises EDITED_OUTSIDE if the next push of a build that has pushed before would undo changes. Changes nothing."""
        self.http.timeout = CHECK_PATIENCE_S
        base = self._repo(repo).get("default_branch") or "main"
        target = target_branch(slug, branch)
        target_sha = self._ref(repo, target)
        base_sha = None if target_sha else self._ref(repo, base)
        if target_sha or base_sha:
            self._tree_unless_edited(repo, target, target_sha, base, base_sha, build, True)

    def free_branch(self, repo, slug, branch) -> str:
        """A name for a new branch next to this one. Not in kaisen/ for a branch of somebody's own, because those mirror the build."""
        target = target_branch(slug, branch)
        stem = target if target.startswith("kaisen/") or target.endswith("-kaisen") else target + "-kaisen"
        for name in ([stem] if stem != target else []) + [f"{stem}-{n}" for n in range(2, 30)]:
            if self._ref(repo, name) is None:
                return name
        raise GitHubError("There are too many branches of this build already. Delete some on GitHub.", "too_many_branches")

    def push(self, repo, files, slug, branch, message, open_pr, build=0, known=False) -> PushResult:
        info = self._repo(repo)
        base = info.get("default_branch") or "main"
        base_sha = self._ref(repo, base)
        seeded = False
        if base_sha is None:  # empty repository: the Git Data API needs a first commit
            self._req("PUT", f"/repos/{repo}/contents/README.md", json={
                "message": "Initial commit", "content": base64.b64encode(b"# Kaisen\n").decode()})
            base_sha = self._ref(repo, base)
            seeded = True
            if base_sha is None:
                raise GitHubError("Could not initialise the empty repository", "empty_repo")
        target = target_branch(slug, branch)
        target_sha = base_sha if target == base else self._ref(repo, target)
        parent = target_sha or base_sha
        tree_sha = self._tree_unless_edited(repo, target, target_sha, base, base_sha, build, known)
        entries = []
        for path, content in files:
            blob = self._req("POST", f"/repos/{repo}/git/blobs", json={
                "content": base64.b64encode(content if isinstance(content, bytes) else content.encode()).decode(),
                "encoding": "base64"})
            entries.append({"path": path, "mode": "100644", "type": "blob", "sha": blob["sha"]})
        # On Kaisen's own branch the tree mirrors the project, so deleted files go away;
        # on any other branch, layer onto the existing tree so the user's files are kept.
        tree_req = {"tree": entries}
        if not target.startswith("kaisen/"):
            tree_req["base_tree"] = tree_sha
        tree = self._req("POST", f"/repos/{repo}/git/trees", json=tree_req)
        marked = f"{message}\n\nKaisen-Build: {build}\nKaisen-Tree: {tree['sha']}"
        commit = self._req("POST", f"/repos/{repo}/git/commits",
                           json={"message": marked, "tree": tree["sha"], "parents": [parent]})
        if target_sha:
            self._req("PATCH", f"/repos/{repo}/git/refs/heads/{target}", json={"sha": commit["sha"], "force": False})
        else:
            self._req("POST", f"/repos/{repo}/git/refs", json={"ref": f"refs/heads/{target}", "sha": commit["sha"]})
        pr_url = None
        if open_pr and target != base:
            try:
                pr = self._req("POST", f"/repos/{repo}/pulls", json={
                    "title": message, "head": target, "base": base, "body": "Opened by Kaisen."})
                pr_url = pr.get("html_url")
            except GitHubError as e:
                if e.status != 422:  # 422 = a PR for this branch already exists
                    raise
        return PushResult(target, commit["sha"], branch_url(repo, target), pr_url, seeded)


@dataclass
class FakeGitHub:
    empty: bool = False
    can_push: bool = True
    fail: "GitHubError | Exception | None" = None  # raised by push() to exercise a failure mode
    edited: bool = False  # somebody else has changed the branch
    checks: int = 0
    pushes: list = field(default_factory=list)

    def check_repo(self, repo: str) -> str:
        if not REPO_RE.match(repo):
            raise GitHubError("Repo must look like owner/name")
        if not self.can_push:
            raise GitHubError(f"Token can read {repo} but has no push permission", "no_permission")
        return f"OK: can push to {repo}"

    def check_outside(self, repo, slug, branch, build) -> None:
        self.checks += 1
        if self.fail is not None:
            raise self.fail
        if self.edited:
            raise _edited(repo, target_branch(slug, branch), "e" * 40)

    def free_branch(self, repo, slug, branch) -> str:
        self.edited = False
        return target_branch(slug, branch) + "-2"

    def push(self, repo, files, slug, branch, message, open_pr, build=0, known=False) -> PushResult:
        if not REPO_RE.match(repo):
            raise GitHubError("Repo must look like owner/name", "bad_repo")
        if self.fail is not None:
            raise self.fail
        if not self.can_push:
            raise GitHubError(f"GitHub refused the push to {repo}: the token has no write access", "no_permission", 403)
        target = target_branch(slug, branch)
        if self.edited:
            raise _edited(repo, target, "e" * 40)
        self.pushes.append({"repo": repo, "branch": target, "files": dict(files), "pr": open_pr, "seeded": self.empty})
        seeded, self.empty = self.empty, False
        return PushResult(target, "f" * 40, branch_url(repo, target),
                          f"https://github.com/{repo}/pull/1" if open_pr else None, seeded)
