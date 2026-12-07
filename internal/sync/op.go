// Package sync reconciles a documentation tree against a BookStack instance.
//
// Reconciliation is split into a planner, which reads and produces a Plan, and
// an applier, which executes one. Both `plan` and `sync` run the same planner;
// `plan` simply stops before applying. There is deliberately no separate
// preview path, because a dry run that can diverge from the real run is
// worthless — see CLAUDE.md rule 4.
package sync

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tobeck/shelfpress/internal/bookstack"
)

// Tags shelfpress writes onto everything it creates.
//
// These are a compatibility surface: they live in users' BookStack instances
// and are how a later run recognises its own content. Renaming one strands
// every existing page, so it may only change through an explicit migration —
// see CLAUDE.md rule 2.
const (
	// TagSource records the repo-relative path of the file a page came from.
	TagSource = "sp-source"

	// TagManagedBy marks content shelfpress created.
	TagManagedBy = "sp-managed-by"

	// TagRepo scopes content to one repository, so several repos can publish
	// into the same BookStack without colliding.
	TagRepo = "sp-repo"

	// ManagedByValue is the value of TagManagedBy.
	ManagedByValue = "shelfpress"
)

// OpKind identifies what an operation does.
type OpKind string

// The operations v0.1 can plan. Deletes arrive in v0.3.
const (
	OpCreateShelf      OpKind = "create-shelf"
	OpCreateBook       OpKind = "create-book"
	OpCreatePage       OpKind = "create-page"
	OpUpdatePage       OpKind = "update-page"
	OpUpdateShelfBooks OpKind = "update-shelf-books"
	OpDeletePage       OpKind = "delete-page"
	OpDeleteBook       OpKind = "delete-book"
)

// Op is a single change to make in BookStack.
//
// The applier fills in IDs that are only known at apply time, so an Op created
// by the planner may reference a book that does not exist yet.
type Op struct {
	// Kind is what this operation does.
	Kind OpKind

	// Target describes the affected object for humans, e.g. `page "Use
	// Quarkus"`. It is never used to look anything up.
	Target string

	// Detail is an optional clarifying phrase, such as why an update was
	// planned or which book a page belongs to.
	Detail string

	// ID is the BookStack identifier of an existing object this operation
	// modifies. Zero for creations.
	ID int

	// BookName is the book a page belongs to. The applier resolves it to an
	// ID, since the book may itself be created earlier in the same plan.
	BookName string

	// Shelf, Book and Page carry the payload for whichever kind applies.
	Shelf *bookstack.ShelfInput
	Book  *bookstack.BookInput
	Page  *bookstack.PageInput
}

// String renders an operation for logs and reports.
func (o Op) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", o.Kind, o.Target)
	if o.Detail != "" {
		fmt.Fprintf(&b, " (%s)", o.Detail)
	}
	return b.String()
}

// Plan is the ordered set of operations that would make BookStack match the
// repository. Order is significant: a page cannot be created before its book.
type Plan struct {
	// Ops are applied in order.
	Ops []Op

	// ShelfName is the shelf this plan targets, for reporting.
	ShelfName string

	// ShelfExists records whether the shelf was already present.
	ShelfExists bool

	// Unmanaged lists pages carrying shelfpress tags whose source file is
	// gone. v0.1 only reports them; pruning arrives in v0.3.
	Unmanaged []Orphan
}

// Orphan is managed content whose source file no longer exists.
type Orphan struct {
	PageID     int
	Title      string
	SourcePath string

	// BookID is the book holding the page, so the planner can tell when a
	// prune leaves a book empty.
	BookID int
}

// IsEmpty reports whether the plan would change nothing.
func (p Plan) IsEmpty() bool { return len(p.Ops) == 0 }

// Summary counts operations by kind.
func (p Plan) Summary() map[OpKind]int {
	counts := make(map[OpKind]int, len(p.Ops))
	for _, op := range p.Ops {
		counts[op.Kind]++
	}
	return counts
}

// Count returns the number of operations.
func (p Plan) Count() int { return len(p.Ops) }

// managedTags returns the tags every object shelfpress creates carries.
func managedTags(repo string) bookstack.Tags {
	return bookstack.Tags{
		{Name: TagManagedBy, Value: ManagedByValue},
		{Name: TagRepo, Value: repo},
	}
}

// MaxFieldLen is where BookStack silently truncates a page title, a tag name
// and a tag value.
//
// Observed against BookStack 26.09.3, not documented by BookStack and not a
// shelfpress choice: 191 characters store exactly, 192 truncates to 191. The
// limit counts characters rather than bytes, so 200 multi-byte characters also
// truncate to 191. Recorded in docs/ARCHITECTURE.md and pinned by
// test/integration/roundtrip_test.go.
const MaxFieldLen = 191

// MaxTagValueLen is the limit as it applies to a tag value.
//
// Deprecated: use MaxFieldLen. Kept as an alias because the limit turned out
// to be one shared limit rather than a tag-specific one.
const MaxTagValueLen = MaxFieldLen

// storedSource returns the sp-source value BookStack will hold for a path.
//
// Identity has to be compared in the form BookStack actually stores, not the
// form shelfpress sent. Comparing the full path against a truncated stored
// value makes a long-path page look both missing (so it is created again) and
// orphaned (so pruning would delete it) on every run, while the file never
// changed.
//
// Truncation is rune-aware: slicing bytes could split a multi-byte character
// and produce a key that never matches what the API returns.
func storedSource(sourcePath string) string {
	return truncateRunes(sourcePath, MaxFieldLen)
}

// truncateRunes cuts s to at most limit characters.
//
// Rune-aware deliberately: slicing bytes could split a multi-byte character
// and produce a value that never matches what the API returns.
func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

// storedTitle returns the page name BookStack will hold for a title.
//
// BookStack trims whitespace from both ends and then truncates, so a title has
// to be compared in that form. Comparing the full title against the stored one
// makes a long-titled page report "title changed" on every run even though the
// file never changed — a rule 5 violation, and the same shape as the sp-source
// defect above.
//
// The trim is belt-and-braces: internal/document already trims a resolved
// title, but relying on that leaves this comparison correct only by a
// coincidence in another package.
func storedTitle(title string) string {
	return truncateRunes(strings.TrimSpace(title), MaxFieldLen)
}

// pageTags returns the tags for a page created from the given source file.
func pageTags(repo, sourcePath string) bookstack.Tags {
	return append(managedTags(repo), bookstack.Tag{Name: TagSource, Value: sourcePath})
}

// isManaged reports whether content carries shelfpress's marker for this repo.
//
// Anything failing this check belongs to the user and must never be modified
// or deleted — see CLAUDE.md rule 3.
func isManaged(tags bookstack.Tags, repo string) bool {
	owner, ok := tags.Get(TagManagedBy)
	if !ok || owner != ManagedByValue {
		return false
	}
	tagged, ok := tags.Get(TagRepo)
	return ok && tagged == repo
}

// sortOrphans orders orphans by source path so reports are deterministic.
func sortOrphans(o []Orphan) {
	slices.SortFunc(o, func(a, b Orphan) int {
		return strings.Compare(a.SourcePath, b.SourcePath)
	})
}
