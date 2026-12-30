"""scripts/version.sh: the version goes up with each commit, by its type."""
import subprocess
from pathlib import Path

import pytest

SCRIPT = Path(__file__).resolve().parent.parent / "scripts/version.sh"


@pytest.fixture()
def repo(tmp_path):
    def git(*args):
        subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", *args],
                       cwd=tmp_path, check=True, capture_output=True)

    def commit(message, version=None):
        if version:
            (tmp_path / "VERSION").write_text(version + "\n")
            git("add", "VERSION")
        git("commit", "--allow-empty", "-m", message)

    def version():
        return subprocess.run([str(SCRIPT)], cwd=tmp_path, capture_output=True, text=True)
    git("init", "-q", "-b", "main")
    commit("feat: before versions")
    commit("feat: first version", "0.2.0")
    return git, commit, version


@pytest.mark.parametrize("message,expected", [
    ("feat: x", "0.3.0"), ("feat(cli): x", "0.3.0"), ("fix: x", "0.2.1"), ("perf(api): x", "0.2.1"), ("refactor: x", "0.2.1"), ("build: x", "0.2.1"),
    ("chore(deps): Bump x (#1)", "0.2.1"), ("Merge pull request #1", "0.2.1"), ("no type", "0.2.1"), ("fix: $(touch pwned) `x` '; \"", "0.2.1"),
    ("docs: x", "0.2.0"), ("docs(cli): x", "0.2.0"), ("test: x", "0.2.0"), ("ci: x", "0.2.0"), ("chore: x", "0.2.0"), ("chore(deps-dev): x", "0.2.0"),
    ("feat!: x", "0.3.0"), ("fix(api)!: x", "0.3.0"), ("fix: x\n\nBREAKING CHANGE: y", "0.3.0"), ("fix: x\n\nnot a BREAKING CHANGE: y", "0.2.1"),
])
def test_one_commit(repo, tmp_path, message, expected):
    _, commit, version = repo
    assert version().stdout == "0.2.0\n"
    commit(message)
    assert version().stdout == expected + "\n"
    assert not list(tmp_path.glob("pwned"))


def test_commits_add_up_and_version_starts_over(repo):
    _, commit, version = repo
    for message in ("fix: a", "docs: b", "feat: c", "fix: d", "chore(deps): e"):
        commit(message)
    assert version().stdout == "0.3.2\n"
    commit("feat: stable", "1.0.0")  # the commit that sets it has exactly that version
    assert version().stdout == "1.0.0\n"
    commit("fix: f")
    commit("feat!: g")
    assert version().stdout == "2.0.0\n"


def test_an_older_commit_keeps_its_version(repo):
    git, commit, version = repo
    commit("fix: a")
    commit("feat: b")
    git("checkout", "-q", "HEAD~1")
    assert version().stdout == "0.2.1\n"


def test_a_pull_request_counts_once(repo):
    git, commit, version = repo
    git("checkout", "-qb", "topic")
    commit("fix: a")
    commit("fix: b")
    git("checkout", "-q", "main")
    git("merge", "--no-ff", "-m", "feat: the topic", "topic")
    assert version().stdout == "0.3.0\n"


def test_refuses_what_it_cannot_count(repo, tmp_path):
    git, commit, version = repo
    commit("fix: a")
    git("clone", "-q", "--depth", "1", f"file://{tmp_path}", str(tmp_path / "shallow"))
    shallow = subprocess.run([str(SCRIPT)], cwd=tmp_path / "shallow", capture_output=True, text=True)
    assert shallow.returncode == 1 and "full git history" in shallow.stderr
    commit("feat: bad", "next")
    bad = version()
    assert bad.returncode == 1 and "must look like" in bad.stderr and bad.stdout == ""
