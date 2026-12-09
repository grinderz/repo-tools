package cli

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/grinderz/repo-tools/internal/config"
	"github.com/grinderz/repo-tools/internal/gitx"
	"github.com/grinderz/repo-tools/internal/run"
)

// The GitLab CI templates of another project — include: [{project:
// group/ci-templates, file: build.yml, ref: master}] — are read when the
// pipeline starts, from the ref the entry names, the project's default branch
// without one. On a release branch that is the wrong branch: the pipeline
// would keep changing with the templates' dev branch while every other
// internal dependency is frozen. deps freeze pins such an include of a
// configured project to the branch that project works on in this config, the
// rule the module pins and the Renovate presets follow, and repo check holds
// the file to it. An include of a project outside the config, and a local,
// remote or template include, is GitLab's to resolve and left as written.

// gitlabCIFile is the pipeline file GitLab reads unless a project says
// otherwise in its settings.
const gitlabCIFile = ".gitlab-ci.yml"

// includeEntry is one include: project entry of a configured project.
type includeEntry struct {
	Slug     string // the project as written
	Provider *config.Project
	Ref      string // "" when the entry names none: the default branch

	key, value, ref *yaml.Node // the project key and value, the ref value (nil without one)
	flow            bool       // the entry is a {flow: mapping}
}

// effectiveRef is the branch the entry reads: the default branch, which repo
// check holds to the dev branch, when it names none.
func (e includeEntry) effectiveRef() string {
	if e.Ref == "" {
		return e.Provider.DevBranch
	}

	return e.Ref
}

// includeChange is one ref the freeze moves, every entry of the same project
// and ref counted once: a project usually includes several files of the same
// templates.
type includeChange struct {
	Slug     string
	Provider *config.Project
	From     string // the ref written, "" for the default branch
	To       string
	Count    int
}

func (c includeChange) String() string {
	name := "include " + c.Slug
	if c.Count > 1 {
		name += fmt.Sprintf(" (%d entries)", c.Count)
	}

	return fmt.Sprintf("%s: %s -> %s", name, presetRefName(c.From), planRef(c.To))
}

// scanIncludes finds the include: project entries in a pipeline file whose
// project is one of the config's on host, the platform the file's project is
// on. A ref written as a variable is the pipeline's to resolve and the entry
// is not reported; neither is an alias, whose anchor is reported where it
// stands.
func scanIncludes(rctx *run.Ctx, host, text string) ([]includeEntry, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, fmt.Errorf("not valid YAML: %w", err)
	}

	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil
	}

	include := mappingValue(doc.Content[0], "include")
	if include == nil {
		return nil, nil
	}

	items := []*yaml.Node{include}
	if include.Kind == yaml.SequenceNode {
		items = include.Content
	}

	var entries []includeEntry

	for _, item := range items {
		if item.Kind != yaml.MappingNode {
			continue // a local include, or an alias
		}

		entry, ok := includeOf(rctx, host, item)
		if ok {
			entries = append(entries, entry)
		}
	}

	return entries, nil
}

// includeOf reads one include mapping; ok is false for any entry that is not
// a project include of the config's.
func includeOf(rctx *run.Ctx, host string, item *yaml.Node) (includeEntry, bool) {
	var entry includeEntry

	for i := 0; i+1 < len(item.Content); i += 2 {
		key, value := item.Content[i], item.Content[i+1]

		switch key.Value {
		case "project":
			entry.key, entry.value = key, value
		case "ref":
			entry.ref = value
		}
	}

	if entry.value == nil || entry.value.Kind != yaml.ScalarNode {
		return entry, false
	}

	if entry.ref != nil && (entry.ref.Kind != yaml.ScalarNode || strings.Contains(entry.ref.Value, "$")) {
		return entry, false
	}

	entry.Slug = entry.value.Value

	entry.Provider = projectBySlug(rctx.Cfg.Projects, host, strings.Trim(entry.Slug, "/"))
	if entry.Provider == nil {
		return entry, false
	}

	if entry.ref != nil {
		entry.Ref = entry.ref.Value
	}

	entry.flow = item.Style&yaml.FlowStyle != 0

	return entry, true
}

// mappingValue is the value of key in a mapping node, nil without it.
func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}

	return nil
}

// textEdit is one change to a line of the file: del runes at col replaced by
// text, or — newLine — text put in as a line of its own after it.
type textEdit struct {
	line, col, del int
	text           string
	newLine        bool
}

// scalarToken is a scalar as written on its line: quoted with either quote,
// or plain up to whatever ends one in a flow collection.
var scalarToken = regexp.MustCompile(`^(?:"(?:[^"\\]|\\.)*"|'(?:[^']|'')*'|[^\s,#\]}]+)`)

// tokenLen is the length in runes of the scalar written at node.
func tokenLen(lines []string, node *yaml.Node) int {
	line := []rune(lines[node.Line-1])

	col := node.Column - 1
	if col > len(line) {
		return 0
	}

	return len([]rune(scalarToken.FindString(string(line[col:]))))
}

// yamlRef writes a ref the way the value it replaces was written: in the same
// quotes, or plain when YAML reads it back as the same string.
func yamlRef(ref string, style yaml.Style) string {
	switch {
	case style&yaml.DoubleQuotedStyle != 0:
		return `"` + strings.ReplaceAll(ref, `"`, `\"`) + `"`
	case style&yaml.SingleQuotedStyle != 0:
		return "'" + strings.ReplaceAll(ref, "'", "''") + "'"
	}

	out, err := yaml.Marshal(ref)
	if err != nil {
		return `"` + ref + `"`
	}

	return strings.TrimSuffix(string(out), "\n")
}

// includeWant is the branch an include of provider should read: the one
// provider works on in this config, or — for a file on the consumer's dev
// branch — provider's dev branch. A project kept out of the release lives on
// its dev branch in a release config too, and its pipeline has no business
// with the templates' release branch.
func includeWant(provider *config.Project, onDev bool) string {
	if onDev {
		return provider.DevBranch
	}

	return provider.TargetBranch()
}

// onDevBranch says whether ref, as branchRef gives it, is p's dev branch.
func onDevBranch(p *config.Project, ref string) bool {
	return strings.TrimPrefix(ref, "origin/") == p.DevBranch
}

// rewriteIncludes moves every include of a configured project in text onto
// the branch includeWant names; the text comes back as it was when nothing
// moves. A ref is replaced where it stands, so the file keeps its layout and
// its comments; an entry without one gets one, on a line of its own under the
// project key, or after the project in a flow mapping.
func rewriteIncludes(rctx *run.Ctx, host, text string, onDev bool) (string, []includeChange, error) {
	entries, err := scanIncludes(rctx, host, text)
	if err != nil {
		return text, nil, err
	}

	lines := strings.Split(text, "\n")

	var (
		edits   []textEdit
		changes []includeChange
	)

	for _, entry := range entries {
		want := includeWant(entry.Provider, onDev)
		if entry.effectiveRef() == want {
			continue
		}

		changes = countChange(changes, includeChange{
			Slug: entry.Slug, Provider: entry.Provider, From: entry.Ref, To: want,
		})
		edits = append(edits, entry.edit(lines, want))
	}

	if len(edits) == 0 {
		return text, nil, nil
	}

	return applyEdits(lines, edits), changes, nil
}

// edit is how the entry comes to read want: its ref replaced where it
// stands, or one added under the project key — after the project in a flow
// mapping.
func (e includeEntry) edit(lines []string, want string) textEdit {
	switch {
	case e.ref != nil:
		return textEdit{
			line: e.ref.Line - 1, col: e.ref.Column - 1, del: tokenLen(lines, e.ref),
			text: yamlRef(want, e.ref.Style),
		}
	case e.flow:
		return textEdit{
			line: e.value.Line - 1, col: e.value.Column - 1 + tokenLen(lines, e.value),
			text: ", ref: " + yamlRef(want, 0),
		}
	default:
		return textEdit{
			line: e.value.Line - 1, newLine: true,
			text: strings.Repeat(" ", e.key.Column-1) + "ref: " + yamlRef(want, 0),
		}
	}
}

// countChange adds one entry's move to changes, counted with an earlier one of
// the same project and refs.
func countChange(changes []includeChange, c includeChange) []includeChange {
	i := slices.IndexFunc(changes, func(o includeChange) bool {
		return o.Provider == c.Provider && o.Slug == c.Slug && o.From == c.From && o.To == c.To
	})
	if i >= 0 {
		changes[i].Count++

		return changes
	}

	c.Count = 1

	return append(changes, c)
}

// applyEdits makes the edits bottom up, right to left, so every position
// still points where it did in the text as it was read.
func applyEdits(lines []string, edits []textEdit) string {
	slices.SortStableFunc(edits, func(a, b textEdit) int {
		return cmp.Or(cmp.Compare(b.line, a.line), cmp.Compare(b.col, a.col))
	})

	for _, edit := range edits {
		if edit.newLine {
			lines = slices.Insert(lines, edit.line+1, edit.text)

			continue
		}

		line := []rune(lines[edit.line])
		lines[edit.line] = string(line[:edit.col]) + edit.text + string(line[edit.col+edit.del:])
	}

	return strings.Join(lines, "\n")
}

// planCIIncludes describes what freezing the include refs on ref would do; it
// reads the branch being frozen, as the module pins plan does. A project with
// no pipeline file has nothing to pin.
func planCIIncludes(rctx *run.Ctx, r gitx.Repo, p *config.Project, ref string) ([]string, error) {
	text, found, err := r.FileAt(ref, gitlabCIFile)
	if err != nil || !found {
		return nil, err
	}

	// The freeze runs on a release branch: the providers' branches here.
	_, changes, err := rewriteIncludes(rctx, presetHost(p), text, false)
	if err != nil {
		return nil, fmt.Errorf("%s on %s: %w", gitlabCIFile, refName(ref), err)
	}

	lines := make([]string, 0, len(changes))
	for _, c := range changes {
		lines = append(lines, fmt.Sprintf("%s: %s", gitlabCIFile, c))
	}

	return lines, nil
}

// freezeCIIncludes rewrites the include refs in the checkout's pipeline file.
func freezeCIIncludes(rctx *run.Ctx, r gitx.Repo, p *config.Project) error {
	text, found, err := r.FileAt("", gitlabCIFile)
	if err != nil || !found {
		return err
	}

	updated, changes, err := rewriteIncludes(rctx, presetHost(p), text, false)
	if err != nil {
		return fmt.Errorf("%s: %w", gitlabCIFile, err)
	}

	if len(changes) == 0 {
		return nil
	}

	if err := rewriteFile(r, gitlabCIFile, updated); err != nil {
		return err
	}

	for _, c := range changes {
		fmt.Printf("    %s: %s\n", gitlabCIFile, c)
	}

	return nil
}

// checkCIIncludes reports an include of a configured project that reads
// another branch of it than this config has it on: on a release branch one
// deps freeze has not pinned, on the dev branch one left pinned.
func checkCIIncludes(rctx *run.Ctx, r gitx.Repo, p *config.Project) []string {
	branch := p.TargetBranch()

	// A branch nobody has created yet is checkReleaseBranch's finding.
	ref := branchRef(r, branch)
	if ref == "" {
		return nil
	}

	text, found, err := r.FileAt(ref, gitlabCIFile)
	if err != nil || !found {
		return nil
	}

	onDev := onDevBranch(p, ref)

	_, changes, err := rewriteIncludes(rctx, presetHost(p), text, onDev)
	if err != nil {
		return []string{fmt.Sprintf("gitlab-ci: %s on %s: %v", gitlabCIFile, branch, err)}
	}

	fix := ""
	if !onDev {
		fix = ": deps freeze pins it"
	}

	issues := make([]string, 0, len(changes))

	for _, c := range changes {
		issues = append(issues, fmt.Sprintf("gitlab-ci: %s on %s: include %s reads %s's %s, this config has %s on %s%s",
			gitlabCIFile, branch, c.Slug, c.Provider.Name, presetRefName(c.From), c.Provider.Name, c.To, fix))
	}

	return issues
}

// includeLines reports each included project and ref of a project's pipeline
// file at ref against the branch this config would pin. There is no drift to
// measure: GitLab reads the head of the ref when a pipeline starts.
func includeLines(rctx *run.Ctx, r gitx.Repo, p *config.Project, ref string) []pinReport {
	text, found, err := r.FileAt(ref, gitlabCIFile)
	if err != nil || !found {
		return nil
	}

	entries, err := scanIncludes(rctx, presetHost(p), text)
	if err != nil {
		return []pinReport{{Line: fmt.Sprintf("%s: %v, includes unknown", gitlabCIFile, err), Drifted: true}}
	}

	var (
		reports []pinReport
		seen    []string
	)

	for _, entry := range entries {
		key := entry.Slug + "@" + entry.Ref
		if slices.Contains(seen, key) {
			continue
		}

		seen = append(seen, key)

		label := fmt.Sprintf("ci include %s @ %s: ", entry.Slug, planRef(presetRefName(entry.Ref)))

		if want := includeWant(entry.Provider, onDevBranch(p, ref)); entry.effectiveRef() != want {
			reports = append(reports, pinReport{
				Line:    label + run.Yellow("config would pin "+want+", run deps freeze"),
				Drifted: true,
			})

			continue
		}

		reports = append(reports, pinReport{Line: label + run.Green("ok")})
	}

	return reports
}

// includesProject says whether consumer's pipeline file at ref includes
// templates of p. An unreadable file reads as no: the wait is a courtesy.
func includesProject(rctx *run.Ctx, r gitx.Repo, consumer, p *config.Project, ref string) bool {
	text, found, err := r.FileAt(ref, gitlabCIFile)
	if err != nil || !found {
		return false
	}

	entries, _ := scanIncludes(rctx, presetHost(consumer), text)

	return slices.ContainsFunc(entries, func(e includeEntry) bool { return e.Provider == p })
}
