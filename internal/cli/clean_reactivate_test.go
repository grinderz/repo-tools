package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The parent now needs .former again. Leave sub at an older revision
// without that gitlink, but keep the checkout on disk.
func pinReactivatedSubmodule(t *testing.T, nested bool) (fixture, string, string) {
	t.Helper()

	f, former := withFormerSubmodule(t)
	sub := filepath.Dir(former)
	old := git(t, former, "rev-parse", "HEAD")
	git(t, sub, "checkout", "--quiet", "--detach", "HEAD@{1}")

	if nested {
		inner := t.TempDir()
		initRepo(t, inner)
		writeFile(t, inner, "lib.txt", "original\n")
		writeFile(t, inner, ".gitignore", "ignored.txt\n")
		commit(t, inner, "inner: initial")
		git(t, former, "submodule", "add", "--quiet", inner, "inner")
	} else {
		writeFile(t, former, "lib.txt", "new version\n")
	}

	pin := commit(t, former, "former: new version")
	commit(t, sub, "sub: advance former")
	commit(t, f.parent, "parent: restore sub with former")
	git(t, sub, "checkout", "--quiet", "--detach", f.subRelease)

	if !nested {
		git(t, former, "checkout", "--quiet", "--detach", old)
	}

	return f, former, pin
}

func TestCleanReactivatesRecordedCheckout(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		nested bool
	}{
		{"older recorded pin", false},
		{"same pin with clean inner submodule", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f, former, pin := pinReactivatedSubmodule(t, tc.nested)
			step := planClean(testCtx(), f.project(t), true)

			if step.Skip || strings.Contains(strings.Join(step.Plan, "\n"), "remove clean former submodule") {
				t.Fatalf("expected restoration without removal: %v %q", step.Plan, step.Warn)
			}

			if err := step.Exec(); err != nil {
				t.Fatal(err)
			}

			if got := git(t, former, "rev-parse", "HEAD"); got != pin {
				t.Errorf("former checkout at %s, expected %s", got, pin)
			}

			if got := git(t, f.parent, "status", "--porcelain"); got != "" {
				t.Errorf("parent still dirty: %s", got)
			}
		})
	}
}

func TestCleanProtectsInnerWorkOnReactivation(t *testing.T) {
	t.Parallel()

	for _, file := range []string{"lib.txt", "ignored.txt"} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()

			f, former, _ := pinReactivatedSubmodule(t, true)
			inner := filepath.Join(former, "inner")
			writeFile(t, inner, file, "local work\n")

			step := planClean(testCtx(), f.project(t), true)
			if !step.Skip && step.Exec() == nil {
				t.Error("reactivation with local work should be blocked")
			}

			if got, err := os.ReadFile(filepath.Join(inner, file)); err != nil || string(got) != "local work\n" {
				t.Errorf("inner file changed: %q, err %v", got, err)
			}
		})
	}
}

func TestCleanReactivatesUninitializedInnerSubmodule(t *testing.T) {
	t.Parallel()

	for _, state := range []string{"empty", "absent"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()

			f, former, _ := pinReactivatedSubmodule(t, true)
			inner := filepath.Join(former, "inner")
			pin := git(t, former, "rev-parse", "HEAD:inner")
			git(t, former, "submodule", "deinit", "--", "inner")

			if state == "absent" {
				if err := os.Remove(inner); err != nil {
					t.Fatal(err)
				}
			}

			step := planClean(testCtx(), f.project(t), true)
			if step.Skip {
				t.Fatalf("expected to restore an uninitialized inner checkout: %s", step.Warn)
			}

			if err := step.Exec(); err != nil {
				t.Fatal(err)
			}

			if got := git(t, inner, "rev-parse", "HEAD"); got != pin {
				t.Errorf("inner checkout at %s, expected %s", got, pin)
			}
		})
	}
}

// The file is in the inner checkout, but only its parent can fetch the
// missing commit that tells us which inner pin to inspect.
func TestCleanNestedFileReportsMissingAncestorPin(t *testing.T) {
	t.Parallel()

	f, former := withFormerSubmodule(t)
	sub := filepath.Dir(former)
	git(t, sub, "checkout", "--quiet", "--detach", "HEAD@{1}")
	writeFile(t, former, "notes.txt", "local work\n")
	writeFile(t, f.sub, "new.txt", "upstream\n")
	pin := commit(t, f.sub, "sub: new version")
	git(t, f.parent, "update-index", "--cacheinfo", "160000,"+pin+",sub")
	git(t, f.parent, "commit", "--quiet", "-m", "parent: record unfetched pin")

	step := planClean(testCtx(), f.project(t), false)
	_, hint, _ := strings.Cut(step.Warn, "fetch")

	if !step.Skip || !strings.Contains(step.Warn, pin) ||
		!strings.Contains(hint, sub) || strings.Contains(hint, former) {
		t.Fatalf("expected missing pin %s and fetch in %q: %+v", pin, sub, step)
	}
}
