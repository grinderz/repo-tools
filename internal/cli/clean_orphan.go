package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/grinderz/repo-tools/internal/gitx"
)

const treeKind = "tree"

// A checkout left behind by a branch switch is no longer in .gitmodules.
// Keep the immediate parent for Git and the full project path for review.
type nestedCheckout struct {
	parent gitx.Repo
	path   string
	rel    string
	pin    string
	keep   string
	active bool
}

type cleanTargets struct {
	untracked bool
	changed   []string
	dropped   []string
	nested    []nestedCheckout
	remove    []nestedCheckout
}

// Look up the paths the reset and recursive submodule update will install.
// A missing local pin is different from an absent path in a known tree.
type restoreTree struct {
	repo    gitx.Repo
	prefix  string
	ref     string
	missing error
	paths   map[string]string // tree, blob, or the full commit ID of a gitlink
}

func readRestoreTree(r gitx.Repo, prefix, ref string) restoreTree {
	tree := restoreTree{repo: r, prefix: prefix, ref: ref}

	out, err := r.Stdout("git", "ls-tree", "-r", "-t", "-z", ref)
	if err != nil {
		tree.missing = fmt.Errorf("%w %q locally, fetch in %q before retrying", errNoRestorePin, ref, r.Dir)

		return tree
	}

	tree.paths = make(map[string]string)

	for line := range strings.SplitSeq(out, "\x00") {
		meta, path, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}

		_, rest, _ := strings.Cut(meta, " ")
		kind, oid, _ := strings.Cut(rest, " ")

		if kind == "commit" {
			tree.paths[path] = oid
		} else {
			tree.paths[path] = kind
		}
	}

	return tree
}

// A tracked file replacing an ancestor directory would destroy the entire
// directory, even if the nested repository itself has no entry in the tree.
func (tree restoreTree) obstacle(path string) string {
	for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
		if entry := tree.paths[dir]; entry != "" && entry != treeKind {
			return dir
		}
	}

	return ""
}

func scanClean(r gitx.Repo, untracked bool) (cleanTargets, error) {
	targets := cleanTargets{untracked: untracked}
	if err := targets.scan(readRestoreTree(r, "", "HEAD")); err != nil {
		return cleanTargets{}, err
	}

	return targets, nil
}

// Git lists the pin changes. Visit the contents separately, so a kept
// checkout does not show up as a discard at every level above it.
func (targets *cleanTargets) scan(tree restoreTree) error {
	lines, err := tree.repo.Lines("status", "--porcelain", "--untracked-files=no", "--ignore-submodules=dirty")
	if err != nil {
		return err
	}

	for _, line := range lines {
		status, path, _ := strings.Cut(strings.TrimSpace(line), " ")
		targets.changed = append(targets.changed, status+" "+filepath.Join(tree.prefix, path))
	}

	// Ignored repositories can also be overwritten by --force. Inspect
	// them for collisions only, never add them to the deletion list.
	ignored, err := tree.repo.Stdout("git", "ls-files", "-z", "-t", "--others", "--ignored", "--exclude-standard")
	if err != nil {
		return err
	}

	for line := range strings.SplitSeq(ignored, "\x00") {
		if path, ok := strings.CutPrefix(line, "? "); ok {
			if err := targets.checkPath(tree, path, true); err != nil {
				return err
			}
		}
	}

	out, err := tree.repo.Stdout("git", "ls-files", "-z", "-t", "--stage", "--others", "--exclude-standard")
	if err != nil {
		return err
	}

	return targets.scanIndex(tree, out)
}

// An unmerged gitlink has an M tag and up to three index entries. The
// mode, not the tag or stage, identifies a submodule needing review.
func (targets *cleanTargets) scanIndex(tree restoreTree, out string) error {
	seen := make(map[string]bool)

	for line := range strings.SplitSeq(out, "\x00") {
		if path, ok := strings.CutPrefix(line, "? "); ok {
			if err := targets.checkPath(tree, path, false); err != nil {
				return err
			}

			continue
		}

		_, entry, _ := strings.Cut(line, " ")
		meta, path, ok := strings.Cut(entry, "\t")

		if !ok || !strings.HasPrefix(meta, gitlinkMode+" ") || seen[path] {
			continue
		}

		seen[path] = true
		if err := targets.scanSubmodule(tree, path); err != nil {
			return err
		}
	}

	return nil
}

func (targets *cleanTargets) scanSubmodule(tree restoreTree, path string) error {
	sub := gitx.Repo{Dir: filepath.Join(tree.repo.Dir, path)}
	if !realDirectory(tree.repo.Dir, path) || !sub.IsRepoRoot() {
		return nil
	}

	rel := filepath.Join(tree.prefix, path)
	if above := tree.obstacle(path); above != "" {
		return fmt.Errorf("restoring %q would overwrite submodule %q: %w", filepath.Join(tree.prefix, above), rel, errDirty)
	}

	if tree.missing != nil {
		// The ancestor's pin is the one to fetch. Keep that diagnostic
		// while looking for files at risk in deeper worktrees.
		tree.repo, tree.prefix = sub, rel

		return targets.scan(tree)
	}

	pin := tree.paths[path]

	switch pin {
	case "":
		// Its files will stay on disk after the pin is restored.
		targets.dropped = append(targets.dropped, rel)

		return nil
	case treeKind, "blob":
		return fmt.Errorf("restoring %q would replace a submodule: %w", rel, errDirty)
	}

	return targets.scan(readRestoreTree(sub, rel, pin))
}

// Without --directory, Git reports individual files but stops at nested
// repositories, marking them with a trailing slash.
func (targets *cleanTargets) checkPath(tree restoreTree, path string, ignored bool) error {
	path, nested := strings.CutSuffix(path, "/")
	rel := filepath.Join(tree.prefix, path)

	if !nested && !ignored && targets.untracked {
		targets.changed = append(targets.changed, fmt.Sprintf("?? %q", rel))

		return nil
	}

	if tree.missing != nil {
		return fmt.Errorf("cannot check %q: %w", rel, tree.missing)
	}

	if above := tree.obstacle(path); above != "" {
		return fmt.Errorf("restoring %q would overwrite %q: %w", filepath.Join(tree.prefix, above), rel, errDirty)
	}

	pin := tree.paths[path]
	if pin != "" && (!nested || pin == treeKind || pin == "blob") {
		return fmt.Errorf("restoring pins would overwrite untracked path %q: %w", rel, errDirty)
	}

	if !nested || (ignored && pin == "") {
		return nil
	}

	return targets.addNested(tree, path, pin)
}

func (targets *cleanTargets) addNested(tree restoreTree, path, pin string) error {
	rel := filepath.Join(tree.prefix, path)
	item := nestedCheckout{parent: tree.repo, path: path, rel: rel, active: pin != ""}
	item.pin, item.keep = item.inspect(tree.ref, pin)

	switch {
	case item.active && item.keep != "":
		return fmt.Errorf("cannot reactivate submodule %q (%s): %w", rel, item.keep, errDirty)
	case item.active:
		// This checkout will be tracked again, never remove it.
	case item.keep == "" && targets.untracked:
		targets.remove = append(targets.remove, item)
		targets.changed = append(targets.changed, fmt.Sprintf("?? %q (former submodule)", rel))
	case item.keep == "":
		item.keep = "former submodule, review with --untracked --dry-run"
	}

	targets.nested = append(targets.nested, item)

	return nil
}

func realDirectory(root, path string) bool {
	base, err := filepath.EvalSymlinks(root)
	if err != nil || !filepath.IsLocal(path) {
		return false
	}

	dir := filepath.Join(base, path)
	resolved, err := filepath.EvalSymlinks(dir)

	return err == nil && resolved == dir
}

// Even a clone of the same commit at the same path belongs to the user.
// Require the parent's own module storage and an exact recorded gitlink.
func (item nestedCheckout) inspect(target, wanted string) (string, string) {
	sub := gitx.Repo{Dir: filepath.Join(item.parent.Dir, item.path)}

	if !realDirectory(item.parent.Dir, item.path) {
		return "", "not a direct worktree"
	}

	info, err := os.Lstat(filepath.Join(sub.Dir, ".git"))
	if err != nil || !info.Mode().IsRegular() {
		return "", "independent repository or missing gitfile"
	}

	pin, err := sub.Stdout("git", "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", "cannot verify checkout HEAD"
	}

	ref := target
	if pin != wanted {
		ref = item.recordedAt(pin)
		if ref == "" {
			return "", "no matching historical submodule pin"
		}
	}

	name, err := item.parent.SubmoduleNameByPathAt(ref, item.path)
	if err != nil || !filepath.IsLocal(name) || !ownsCheckout(item.parent, sub, name) {
		return "", "cannot verify submodule ownership"
	}

	if item.active && ref != target {
		newName, err := item.parent.SubmoduleNameByPathAt(target, item.path)
		if err != nil || newName != name {
			return "", "submodule identity changed"
		}
	}

	if reason := checkoutChanges(sub, item.active); reason != "" {
		return "", reason
	}

	return pin, ""
}

// A fetch can put a newer pin in the reflog. --find-object also matches
// commits replacing our pin, so check the new side of each change.
func (item nestedCheckout) recordedAt(pin string) string {
	refs, err := item.parent.Stdout("git", literalPaths, "log", "--format=%H", "--no-show-signature",
		"--reflog", "--no-renames", "--diff-filter=AM", "--find-object="+pin, "--", item.path)
	if err != nil {
		return ""
	}

	for ref := range strings.FieldsSeq(refs) {
		entry, err := item.parent.Stdout("git", literalPaths, "ls-tree", "-z", ref, "--", item.path)
		if err == nil && entry == gitlinkMode+" commit "+pin+"\t"+item.path+"\x00" {
			return ref
		}
	}

	return ""
}

func ownsCheckout(parent, sub gitx.Repo, name string) bool {
	base, err := parent.Stdout("git", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false
	}

	dir, err := sub.Stdout("git", "rev-parse", "--absolute-git-dir")

	return err == nil && dir == filepath.Join(base, "modules", name) && sub.IsRepoRoot()
}

// A second force would delete ignored files too. Refuse hidden index
// changes and further modules. During reactivation, nested modules will
// be restored too, so require a clean checkout at each recorded pin.
func checkoutChanges(sub gitx.Repo, active bool) string {
	status, err := sub.Git("-c", "core.fsmonitor=false", "status", "--porcelain=v2", "-z", "--ignored",
		"--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return "cannot check local changes"
	}

	for entry := range strings.SplitSeq(status, "\x00") {
		// Git reports a missing, uninitialised worktree as an unstaged
		// deletion. Only allow that exact state for a gitlink being restored.
		if entry == "" || (active && strings.HasPrefix(entry, "1 .D S... 160000 160000 000000 ")) {
			continue
		}

		return "local changes, untracked or ignored files"
	}

	files, err := sub.Stdout("git", "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return "cannot verify the index"
	}

	for file := range strings.SplitSeq(files, "\x00") {
		if strings.HasPrefix(file, "H "+gitlinkMode+" ") {
			if !active {
				return "contains submodules"
			}

			_, path, _ := strings.Cut(file, "\t")
			if reason := innerCheckoutChanges(sub, path, strings.Fields(file)[2]); reason != "" {
				return path + ": " + reason
			}
		}

		if file != "" && !strings.HasPrefix(file, "H ") {
			return "index may hide local changes"
		}
	}

	return ""
}

func innerCheckoutChanges(sub gitx.Repo, path, pin string) string {
	dir := filepath.Join(sub.Dir, path)

	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return ""
	}

	if err == nil && info.IsDir() {
		if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 {
			return ""
		}
	}

	inner := nestedCheckout{parent: sub, path: path, active: true}
	_, reason := inner.inspect("HEAD", pin)

	return reason
}

// Recheck after the last prompt and before any reset or ordinary clean.
// In particular, losing the gitfile would expose the whole directory to -fd.
func (targets *cleanTargets) recheck(r gitx.Repo) error {
	current, err := scanClean(r, targets.untracked)
	if err != nil {
		return err
	}

	if !slices.Equal(current.nested, targets.nested) || !slices.Equal(current.changed, targets.changed) ||
		!slices.Equal(current.dropped, targets.dropped) {
		return fmt.Errorf("working tree changed since review: %w", errDirty)
	}

	return nil
}

// Never apply a second -f to the general sweep or the recursive foreach.
func (targets *cleanTargets) removeFormer(r gitx.Repo) error {
	for _, item := range targets.remove {
		current, err := scanClean(r, true)
		if err != nil {
			return err
		}

		if !slices.Contains(current.remove, item) {
			return fmt.Errorf("former submodule %q changed since review: %w", item.rel, errDirty)
		}

		if _, err := item.parent.Git(literalPaths, "clean", "-ffd", "--", item.path); err != nil {
			return err
		}
	}

	return nil
}
