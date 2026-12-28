package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Restoring the recorded pin can leave a checkout that was still tracked
// when the user saw the plan. Only the next plan can approve its removal.
func TestCleanNewFormerSubmoduleNeedsAnotherReview(t *testing.T) {
	t.Parallel()

	f, former := withFormerSubmodule(t)
	sub := filepath.Dir(former)
	p := f.project(t)
	git(t, sub, "checkout", "--quiet", "--detach", "HEAD@{1}")

	step := planClean(testCtx(), p, true)
	if step.Skip || strings.Contains(strings.Join(step.Plan, "\n"), "sub/.former") {
		t.Fatalf("expected only a pin restore, got %v %q", step.Plan, step.Warn)
	}

	err := step.Exec()
	if err == nil || !strings.Contains(err.Error(), "sub/.former") ||
		(!strings.Contains(err.Error(), "again") && !strings.Contains(err.Error(), "rerun")) {
		t.Errorf("expected a retry hint naming the newly untracked checkout, got %v", err)
	}

	if got := git(t, sub, "status", "--porcelain"); got != "?? .former/" {
		t.Fatalf("first pass should leave the unreviewed checkout alone: %q", got)
	}

	step = planClean(testCtx(), p, true)
	if step.Skip || !strings.Contains(strings.Join(step.Plan, "\n"), "sub/.former") {
		t.Fatalf("missing checkout in the second plan: %v %q", step.Plan, step.Warn)
	}

	if err := step.Exec(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(former); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkout still present after the second pass: %v", err)
	}

	if got := git(t, f.parent, "status", "--porcelain"); got != "" {
		t.Errorf("parent still dirty: %s", got)
	}
}

func TestCleanRestoresActiveNestedSubmodule(t *testing.T) {
	t.Parallel()

	f, former := withFormerSubmodule(t)
	sub := filepath.Dir(former)
	pin := git(t, former, "rev-parse", "HEAD")
	git(t, sub, "checkout", "--quiet", "--detach", "HEAD@{1}")
	commit(t, f.parent, "parent: use sub with nested checkout")
	git(t, sub, "checkout", "--quiet", "--detach", f.subRelease)

	step := planClean(testCtx(), f.project(t), true)
	if step.Skip {
		t.Fatalf("missing pin restore: %v %q", step.Plan, step.Warn)
	}

	if strings.Contains(strings.Join(step.Plan, "\n"), "remove clean former submodule") {
		t.Errorf("expected restoration without removal: %v", step.Plan)
	}

	if err := step.Exec(); err != nil {
		t.Errorf("restoring an active checkout should succeed: %v", err)
	}

	if got := git(t, former, "rev-parse", "HEAD"); got != pin {
		t.Errorf("nested checkout at %s, expected %s", got, pin)
	}

	if got := git(t, f.parent, "status", "--porcelain"); got != "" {
		t.Errorf("parent still dirty: %s", got)
	}
}

// A newer pin on a remote branch has never been checked out locally.
// Its timestamp must not disqualify the matching historical checkout.
func TestCleanFormerSubmoduleAfterFetch(t *testing.T) {
	t.Parallel()

	f, former := withFormerSubmodule(t)
	upstream := filepath.Join(f.sub, ".former")
	writeFile(t, upstream, "lib.txt", "newer\n")
	commit(t, upstream, "inner: new version")
	commitOn(t, f.sub, "2035-01-01", "sub: update nested pin")
	git(t, filepath.Dir(former), "fetch", "--quiet", "--no-recurse-submodules", "origin", "develop")

	step := planClean(testCtx(), f.project(t), true)
	if step.Skip || step.Warn != "" {
		t.Fatalf("expected a verified checkout in the plan: %v %q", step.Plan, step.Warn)
	}

	if err := step.Exec(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(former); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected removal of the historical checkout, got %v", err)
	}
}

// Both reset and recursive submodule update can overwrite a repository
// before git clean runs, even without --untracked.
func TestCleanProtectsObstructingRepositories(t *testing.T) {
	t.Parallel()

	for _, mode := range []struct {
		name      string
		untracked bool
	}{{"plain", false}, {"untracked", true}} {
		t.Run("reset/"+mode.name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			writeFile(t, f.parent, "vendor", "tracked file\n")
			commit(t, f.parent, "parent: track vendor")

			if err := os.Remove(filepath.Join(f.parent, "vendor")); err != nil {
				t.Fatal(err)
			}

			git(t, f.parent, "clone", "--quiet", f.sub, "vendor/clone")
			checkBlockedRestore(t, f, filepath.Join(f.parent, "vendor/clone"), mode.untracked)
		})

		t.Run("pin/"+mode.name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			sub := filepath.Join(f.parent, "sub")
			writeFile(t, sub, "tools", "tracked file\n")
			commit(t, sub, "sub: track tools")
			commit(t, f.parent, "parent: pin sub with tools")
			git(t, sub, "checkout", "--quiet", "--detach", f.subRelease)
			git(t, sub, "clone", "--quiet", f.sub, "tools/clone")
			checkBlockedRestore(t, f, filepath.Join(sub, "tools/clone"), mode.untracked)
		})

		t.Run("ignored/"+mode.name, func(t *testing.T) {
			t.Parallel()

			f, former := withFormerSubmodule(t)
			sub := filepath.Dir(former)
			git(t, sub, "checkout", "--quiet", "--detach", "HEAD@{1}")
			commit(t, f.parent, "parent: pin sub with nested checkout")
			git(t, sub, "checkout", "--quiet", "--detach", f.subRelease)
			writeFile(t, git(t, sub, "rev-parse", "--absolute-git-dir"), "info/exclude", "/.former/\n")
			git(t, sub, "check-ignore", "--quiet", ".former")
			checkBlockedRestore(t, f, former, mode.untracked)
		})
	}
}

func checkBlockedRestore(t *testing.T, f fixture, dir string, untracked bool) {
	t.Helper()

	const edit = "local work\n"

	writeFile(t, dir, "lib.txt", edit)

	step := planClean(testCtx(), f.project(t), untracked)
	if step.Skip {
		if step.Warn == "" {
			t.Error("unsafe restore skipped without a warning")
		}
	} else if err := step.Exec(); err == nil {
		t.Errorf("unsafe restore succeeded: %v %q", step.Plan, step.Warn)
	}

	if got, err := os.ReadFile(filepath.Join(dir, "lib.txt")); err != nil || string(got) != edit {
		t.Errorf("local edit lost: got %q, err %v", got, err)
	}
}

func TestCleanMissingPinExplainsBlockedRestore(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	sub := filepath.Join(f.parent, "sub")
	git(t, sub, "clone", "--quiet", f.sub, "scratch")
	writeFile(t, f.sub, "new.txt", "upstream\n")
	pin := commit(t, f.sub, "sub: new version")
	git(t, f.parent, "update-index", "--cacheinfo", "160000,"+pin+",sub")
	git(t, f.parent, "commit", "--quiet", "-m", "parent: record unfetched pin")

	step := planClean(testCtx(), f.project(t), true)
	if !step.Skip || !strings.Contains(step.Warn, pin) || !strings.Contains(step.Warn, "fetch") {
		t.Fatalf("expected the missing pin and a fetch hint: %+v", step)
	}
}

func TestCleanProtectsUntrackedFileInWayOfPin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	sub := filepath.Join(f.parent, "sub")
	writeFile(t, sub, "notes.txt", "from pin\n")
	commit(t, sub, "sub: add notes")
	commit(t, f.parent, "parent: update sub")
	git(t, sub, "checkout", "--quiet", "--detach", f.subRelease)
	writeFile(t, sub, "notes.txt", "local work\n")
	p := f.project(t)

	step := planClean(testCtx(), p, false)
	if !step.Skip || !strings.Contains(step.Warn, "sub/notes.txt") {
		t.Fatalf("default clean must protect local notes: %+v", step)
	}

	step = planClean(testCtx(), p, true)
	if step.Skip || !strings.Contains(strings.Join(step.Plan, "\n"), "sub/notes.txt") {
		t.Fatalf("expected notes in discard list: %+v", step)
	}

	if err := step.Exec(); err != nil {
		t.Fatal(err)
	}

	if got, err := os.ReadFile(filepath.Join(sub, "notes.txt")); err != nil || string(got) != "from pin\n" {
		t.Errorf("expected tracked notes after restore: %q, err %v", got, err)
	}
}

func TestCleanLeavesEditsInDroppedCheckout(t *testing.T) {
	t.Parallel()

	f, former := withFormerSubmodule(t)
	git(t, filepath.Dir(former), "checkout", "--quiet", "--detach", "HEAD@{1}")
	writeFile(t, former, "lib.txt", "keep this edit\n")

	step := planClean(testCtx(), f.project(t), true)
	if step.Skip || !strings.Contains(step.Warn, "sub/.former") ||
		strings.Contains(strings.Join(step.Plan, "\n"), "lib.txt") {
		t.Fatalf("edit in dropped checkout should stay out of discard list: %+v", step)
	}

	if err := step.Exec(); err != nil {
		t.Fatal(err)
	}

	if got, err := os.ReadFile(filepath.Join(former, "lib.txt")); err != nil || string(got) != "keep this edit\n" {
		t.Errorf("edit was lost: %q, err %v", got, err)
	}
}

// Leave all three index stages for sub. The worktree still needs to be
// inspected exactly once before restoring the parent's recorded pin.
func withConflictingPin(t *testing.T) (fixture, string) {
	t.Helper()

	f := newFixture(t)
	sub := filepath.Join(f.parent, "sub")
	writeFile(t, sub, "tools", "tracked file\n")
	commit(t, sub, "sub: track tools")
	commit(t, f.parent, "parent: pin sub with tools")
	git(t, f.parent, "read-tree", "-m", "develop", "HEAD", "HEAD~1")
	git(t, sub, "checkout", "--quiet", "--detach", f.subRelease)

	if got := git(t, f.parent, "status", "--porcelain"); got != "UU sub" {
		t.Fatalf("expected a conflicting submodule pin, got %q", got)
	}

	return f, sub
}

func TestCleanConflictingPinShowsEditsOnce(t *testing.T) {
	t.Parallel()

	f, sub := withConflictingPin(t)
	writeFile(t, sub, "lib.txt", "local edit\n")
	step := planClean(testCtx(), f.project(t), false)
	plan := strings.Join(step.Plan, "\n")

	if step.Skip || !strings.Contains(plan, "UU sub") || strings.Count(plan, "M sub/lib.txt") != 1 {
		t.Fatalf("expected the conflict and one edit in the plan: %q %q", plan, step.Warn)
	}
}

func TestCleanConflictingPinProtectsClone(t *testing.T) {
	t.Parallel()

	for _, mode := range []struct {
		name      string
		untracked bool
	}{{"plain", false}, {"untracked", true}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			f, sub := withConflictingPin(t)
			git(t, sub, "clone", "--quiet", f.sub, "tools/clone")
			checkBlockedRestore(t, f, filepath.Join(sub, "tools/clone"), mode.untracked)
		})
	}
}

func TestCleanProtectsIgnoredFileBeforeFetch(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	sub := filepath.Join(f.parent, "sub")
	writeFile(t, git(t, sub, "rev-parse", "--absolute-git-dir"), "info/exclude", "/local.env\n")
	writeFile(t, sub, "local.env", "local work\n")
	writeFile(t, f.sub, "local.env", "from pin\n")
	pin := commit(t, f.sub, "sub: track local.env")
	git(t, f.parent, "update-index", "--cacheinfo", "160000,"+pin+",sub")
	git(t, f.parent, "commit", "--quiet", "-m", "parent: record unfetched pin")

	step := planClean(testCtx(), f.project(t), true)
	if !step.Skip {
		if err := step.Exec(); err != nil {
			t.Fatal(err)
		}
	}

	if got, err := os.ReadFile(filepath.Join(sub, "local.env")); err != nil || string(got) != "local work\n" {
		t.Errorf("ignored file changed: %q, err %v", got, err)
	}

	if !step.Skip || !strings.Contains(step.Warn, pin) || !strings.Contains(step.Warn, "fetch") {
		t.Fatalf("expected the missing pin and a fetch hint: %+v", step)
	}
}
