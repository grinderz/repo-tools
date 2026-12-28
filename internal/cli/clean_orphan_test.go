package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Visit a newer revision of sub that adds a nested submodule, then go back
// to the parent's pin. Git leaves the old checkout behind as an untracked
// repository, even though sub no longer has a .gitmodules file.
func withFormerSubmodule(t *testing.T) (fixture, string) {
	t.Helper()

	f := newFixture(t)
	inner := t.TempDir()
	initRepo(t, inner)
	writeFile(t, inner, "lib.txt", "original\n")
	writeFile(t, inner, ".gitignore", "ignored.txt\n")
	commit(t, inner, "inner: initial")
	git(t, f.sub, "submodule", "add", "--quiet", inner, ".former")
	newPin := commit(t, f.sub, "sub: add nested submodule")

	sub := filepath.Join(f.parent, "sub")
	git(t, sub, "fetch", "--quiet", "origin", "develop")
	git(t, sub, "checkout", "--quiet", "--detach", newPin)
	git(t, sub, "submodule", "update", "--init", "--recursive")
	git(t, sub, "checkout", "--quiet", "--detach", f.subRelease)

	if got := git(t, sub, "status", "--porcelain"); got != "?? .former/" {
		t.Fatalf("expected the former submodule to be untracked, got %q", got)
	}

	return f, filepath.Join(sub, ".former")
}

func TestCleanFormerSubmodule(t *testing.T) {
	t.Parallel()

	f, former := withFormerSubmodule(t)
	p := f.project(t)

	step := planClean(testCtx(), p, false)
	notice := step.Warn + "\n" + strings.Join(step.Plan, "\n")

	if !strings.Contains(notice, "submodule") || !strings.Contains(notice, "sub/.former") {
		t.Errorf("missing warning about the nested checkout: %q", notice)
	}

	if !step.Skip {
		if err := step.Exec(); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := os.Stat(filepath.Join(former, ".git")); err != nil {
		t.Fatalf("default clean must preserve the checkout: %v", err)
	}

	step = planClean(testCtx(), p, true)
	if step.Skip || !strings.Contains(strings.Join(step.Plan, "\n"), "sub/.former") {
		t.Fatalf("missing checkout in --untracked plan: %v %q", step.Plan, step.Warn)
	}

	if err := step.Exec(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(former); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected removal of the clean former checkout, got %v", err)
	}

	if got := git(t, f.parent, "status", "--porcelain"); got != "" {
		t.Errorf("parent still dirty: %s", got)
	}
}

// A clean status alone does not establish that the checkout belongs to the
// parent or that it is still at the recorded commit.
func TestCleanProtectsNestedRepositories(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		file        string
		localCommit bool
		replace     bool
	}{
		{name: "modified", file: "lib.txt"},
		{name: "untracked", file: "notes.txt"},
		{name: "ignored", file: "ignored.txt"},
		{name: "local commit", file: "lib.txt", localCommit: true},
		{name: "independent clone at the same pin", file: "lib.txt", replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f, former := withFormerSubmodule(t)
			if tc.replace {
				origin := git(t, former, "remote", "get-url", "origin")
				if err := os.Rename(former, filepath.Join(t.TempDir(), "saved")); err != nil {
					t.Fatal(err)
				}

				git(t, f.parent, "clone", "--quiet", origin, former)
				git(t, former, "checkout", "--quiet", "--detach")
			} else {
				writeFile(t, former, tc.file, "local work\n")

				if tc.localCommit {
					commit(t, former, "local work")
				}
			}

			checkNestedPreserved(t, f, former, tc.file)
		})
	}
}

func checkNestedPreserved(t *testing.T, f fixture, former, name string) {
	t.Helper()

	head := git(t, former, "rev-parse", "HEAD")
	file := filepath.Join(former, name)

	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	step := planClean(testCtx(), f.project(t), true)
	if !step.Skip {
		err = step.Exec()
	}

	if err == nil && step.Warn == "" {
		t.Errorf("expected a warning or error about the preserved repository, plan %v", step.Plan)
	}

	if got := git(t, former, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD changed from %s to %s", head, got)
	}

	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(after, before) {
		t.Errorf("local file changed: got %q, want %q (err %v)", after, before, err)
	}
}

func TestCleanRechecksFormerSubmodule(t *testing.T) {
	t.Parallel()

	f, former := withFormerSubmodule(t)
	step := planClean(testCtx(), f.project(t), true)

	if step.Skip || step.Exec == nil {
		t.Fatalf("no removal in plan: %+v", step)
	}

	writeFile(t, former, "ignored.txt", "after review\n")

	if err := step.Exec(); err == nil {
		t.Fatal("a checkout changed since review must not be reported clean")
	}

	if got, err := os.ReadFile(filepath.Join(former, "ignored.txt")); err != nil || string(got) != "after review\n" {
		t.Errorf("file created after planning was lost: %q, err %v", got, err)
	}
}

// Restoring the parent's pin would make the former checkout active and
// submodule update --force would overwrite it before clean could protect it.
func TestCleanProtectsCheckoutWhenRestoringAncestor(t *testing.T) {
	t.Parallel()

	f, former := withFormerSubmodule(t)
	sub := filepath.Dir(former)
	git(t, sub, "checkout", "--quiet", "--detach", "HEAD@{1}")
	commit(t, f.parent, "pin sub with nested checkout")
	git(t, sub, "checkout", "--quiet", "--detach", f.subRelease)
	writeFile(t, former, "lib.txt", "precious\n")

	for _, untracked := range []bool{false, true} {
		step := planClean(testCtx(), f.project(t), untracked)
		if !step.Skip || !strings.Contains(step.Warn, "sub/.former") {
			t.Fatalf("unsafe reset with untracked=%v: %+v", untracked, step)
		}
	}
}

func TestCleanProtectsHiddenEdits(t *testing.T) {
	t.Parallel()

	f, former := withFormerSubmodule(t)
	git(t, former, "update-index", "--assume-unchanged", "lib.txt")
	writeFile(t, former, "lib.txt", "hidden change\n")
	checkNestedPreserved(t, f, former, "lib.txt")
}

// A module's name can differ from its path. The path is literal, even if a
// sibling clone matches the same string interpreted as a Git pathspec.
func TestCleanFormerSubmoduleLiteralPath(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	const path = "path [1]"

	git(t, f.parent, "submodule", "add", "--name", "named", f.sub, path)
	commit(t, f.parent, "add a module with a custom name")
	git(t, f.parent, "checkout", "--detach", "HEAD~1")
	git(t, f.parent, "clone", "--quiet", f.sub, "path 1")

	step := planClean(testCtx(), f.project(t), true)
	if step.Skip || !strings.Contains(step.Warn, "path 1") {
		t.Fatalf("plan should protect the clone: %+v", step)
	}

	if err := step.Exec(); err != nil {
		t.Fatalf("keeping a clone should not stop the batch: %v", err)
	}

	if _, err := os.Stat(filepath.Join(f.parent, path)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("former submodule still present, err %v", err)
	}

	if got := git(t, f.parent, "-C", "path 1", "rev-parse", "HEAD"); got != f.subDevelop {
		t.Errorf("unexpected clone HEAD: %q", got)
	}
}

func TestCleanSkipsOnlyProtectedWork(t *testing.T) {
	t.Parallel()

	f, former := withFormerSubmodule(t)
	writeFile(t, former, "lib.txt", "precious\n")
	p := f.project(t)

	step := planClean(testCtx(), p, true)
	if !step.Skip || !strings.Contains(step.Warn, "local changes") {
		t.Fatalf("want warning and skip: %+v", step)
	}

	writeFile(t, f.parent, "app.txt", "discard this edit\n")

	step = planClean(testCtx(), p, true)
	if !strings.Contains(strings.Join(step.Plan, "\n"), "discard 1 change(s): M app.txt") {
		t.Fatalf("unexpected plan: %+v", step)
	}

	if err := step.Exec(); err != nil {
		t.Fatal(err)
	}

	if got, err := os.ReadFile(filepath.Join(former, "lib.txt")); err != nil || string(got) != "precious\n" {
		t.Errorf("protected work lost: %q, err %v", got, err)
	}
}
