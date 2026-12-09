package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grinderz/repo-tools/internal/config"
	"github.com/grinderz/repo-tools/internal/gitx"
	"github.com/grinderz/repo-tools/internal/run"
)

// ciFileText includes tooling's templates in every way GitLab takes them,
// next to includes rt has no business with.
const ciFileText = `stages: [build]

include:
- project: group/tooling
  file: build.yml
  ref: develop
- project: group/tooling
  file: lint.yml
  ref: "develop"   # quoted, with a comment
- project: 'group/tooling'
  file:
    - a.yml
    - b.yml
- {project: group/tooling, file: c.yml}
- {project: group/tooling, file: d.yml, ref: develop}
- project: group/tooling
  file: e.yml
  ref: $TEMPLATES_REF
- project: other/repo
  file: x.yml
  ref: master
- local: ci/local.yml
- remote: https://example.com/x.yml

# комментарий остаётся
build:
  stage: build
  script: [make]
`

// An include of a configured project follows the branch that project works
// on in this config: a ref is replaced where it stands, quotes and comment
// kept, an entry without one gets one; a ref in a variable, another
// project's include and the other include kinds are left as written.
func TestRewriteIncludes(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	rctx, _ := presetsCtx(t, f, "release-1.0")

	out, changes, err := rewriteIncludes(rctx, "git.example.com", ciFileText, false)
	if err != nil {
		t.Fatal(err)
	}

	want := strings.NewReplacer(
		"  file: build.yml\n  ref: develop\n", "  file: build.yml\n  ref: release-1.0\n",
		`ref: "develop"   #`, `ref: "release-1.0"   #`,
		"- project: 'group/tooling'\n", "- project: 'group/tooling'\n  ref: release-1.0\n",
		"{project: group/tooling, file: c.yml}", "{project: group/tooling, ref: release-1.0, file: c.yml}",
		"file: d.yml, ref: develop}", "file: d.yml, ref: release-1.0}",
	).Replace(ciFileText)
	if out != want {
		t.Errorf("rewritten:\n%s", out)
	}

	lines := make([]string, 0, len(changes))
	for _, c := range changes {
		lines = append(lines, c.String())
	}

	if got := strings.Join(lines, "; "); got != "include group/tooling (3 entries): develop -> release-1.0; "+
		"include group/tooling (2 entries): default branch -> release-1.0" {
		t.Errorf("changes = %s", got)
	}

	// Frozen, the file has nothing left to move; the dev config moves every
	// pinned ref back, the ones the freeze wrote in included.
	if _, changes, _ := rewriteIncludes(rctx, "git.example.com", out, false); len(changes) != 0 {
		t.Errorf("a frozen file must come back as it is: %v", changes)
	}

	// A file on the consumer's dev branch reads tooling's dev branch even in
	// a release config: a project kept out of the release stays off it.
	if _, changes, _ := rewriteIncludes(rctx, "git.example.com", ciFileText, true); len(changes) != 0 {
		t.Errorf("dev branch file in a release config: %v", changes)
	}

	rctx, _ = presetsCtx(t, f, "")

	back, changes, err := rewriteIncludes(rctx, "git.example.com", out, false)
	if err != nil || len(changes) != 1 || changes[0].Count != 5 || changes[0].To != "develop" ||
		!strings.Contains(back, "{project: group/tooling, ref: develop, file: c.yml}") {
		t.Errorf("dev config: %v, %v\n%s", changes, err, back)
	}

	// The slug is local to the project's host.
	if _, changes, _ := rewriteIncludes(rctx, "github.com", out, false); len(changes) != 0 {
		t.Errorf("another host: %v", changes)
	}

	if _, _, err := rewriteIncludes(rctx, "git.example.com", "include: [\n", false); err == nil {
		t.Error("broken YAML must be an error")
	}
}

// A release name YAML would read as a number is quoted; a plain one is not.
func TestYAMLRef(t *testing.T) {
	t.Parallel()

	for ref, want := range map[string]string{"release-1.0": "release-1.0", "1.10": `"1.10"`} {
		if got := yamlRef(ref, 0); got != want {
			t.Errorf("yamlRef(%q) = %s, want %s", ref, got, want)
		}
	}
}

// ciIncludesCtx is the presets fixture with tooling on release-1.0 and the
// parent's release-1.0 carrying ciFileText, unfrozen.
func ciIncludesCtx(t *testing.T) (*run.Ctx, *config.Project, gitx.Repo) {
	t.Helper()

	f := newFixture(t)
	rctx, p := presetsCtx(t, f, "release-1.0")
	r := gitx.Repo{Dir: f.parent}

	if plan, err := planCIIncludes(rctx, r, p, ""); err != nil || len(plan) != 0 {
		t.Fatalf("without a pipeline file: plan = %v, err = %v", plan, err)
	}

	writeFile(t, f.parent, gitlabCIFile, ciFileText)
	commit(t, f.parent, "parent: add pipeline")

	p.ReleaseBranch = "release-1.0"

	return rctx, p, r
}

// Before the freeze the plan, repo check and deps status read the branch
// being frozen and name what is off; the merge wait counts the include as a
// dependency.
func TestCIIncludesBeforeFreeze(t *testing.T) {
	t.Parallel()

	rctx, p, r := ciIncludesCtx(t)

	plan, err := planCIIncludes(rctx, r, p, "release-1.0")
	if err != nil || len(plan) != 2 ||
		plan[0] != ".gitlab-ci.yml: include group/tooling (3 entries): develop -> release-1.0" {
		t.Fatalf("plan = %v, err = %v", plan, err)
	}

	if issues := checkCIIncludes(rctx, r, p); len(issues) != 2 || issues[0] !=
		"gitlab-ci: .gitlab-ci.yml on release-1.0: include group/tooling reads tooling's develop, "+
			"this config has tooling on release-1.0: deps freeze pins it" {
		t.Errorf("check before the freeze: %v", issues)
	}

	if lines := includeLines(rctx, r, p, "release-1.0"); len(lines) != 2 || !lines[0].Drifted {
		t.Errorf("status before the freeze: %v", lines)
	}

	tooling := rctx.Cfg.Projects[1]
	if !includesProject(rctx, r, p, tooling, "release-1.0") || includesProject(rctx, r, p, p, "release-1.0") {
		t.Error("parent includes tooling's templates, not its own")
	}
}

// freezeCIIncludes writes the checkout in place, layout kept; repo check and
// deps status then find nothing off, and a second run nothing to do.
//
//nolint:paralleltest // captureOutput swaps os.Stdout
func TestFreezeCIIncludes(t *testing.T) {
	rctx, p, r := ciIncludesCtx(t)

	out := captureOutput(t, func() {
		if err := freezeCIIncludes(rctx, r, p); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, ".gitlab-ci.yml: include group/tooling (2 entries): default branch -> release-1.0") {
		t.Errorf("output:\n%s", out)
	}

	body, err := os.ReadFile(filepath.Join(r.Dir, gitlabCIFile))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(body), "\n  ref: release-1.0\n") ||
		!strings.Contains(string(body), "# комментарий остаётся") {
		t.Errorf("%s:\n%s", gitlabCIFile, body)
	}

	commit(t, r.Dir, "parent: freeze includes")

	if issues := checkCIIncludes(rctx, r, p); len(issues) != 0 {
		t.Errorf("check after the freeze: %v", issues)
	}

	if lines := includeLines(rctx, r, p, "release-1.0"); len(lines) != 1 || lines[0].Drifted {
		t.Errorf("status after the freeze: %v", lines)
	}

	if out := captureOutput(t, func() {
		if err := freezeCIIncludes(rctx, r, p); err != nil {
			t.Error(err)
		}
	}); out != "" {
		t.Errorf("a frozen file is nothing to report:\n%s", out)
	}
}
