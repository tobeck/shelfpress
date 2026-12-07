package sync

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/tobeck/shelfpress/internal/bookstack"
	"github.com/tobeck/shelfpress/internal/config"
	"github.com/tobeck/shelfpress/internal/scan"
)

// Planner diffs scanned documents against a BookStack instance.
//
// It performs reads only; nothing here writes. That separation is what lets
// `plan` and `sync` share a single code path.
type Planner struct {
	client bookstack.Client
	cfg    config.Config
}

// NewPlanner returns a planner for the given client and configuration.
func NewPlanner(c bookstack.Client, cfg config.Config) *Planner {
	return &Planner{client: c, cfg: cfg}
}

// Plan computes the operations needed to make BookStack match docs.
//
// Running it twice against an unchanged repository produces an empty plan the
// second time; see CLAUDE.md rule 5.
func (p *Planner) Plan(ctx context.Context, docs []scan.Document) (Plan, error) {
	state, err := p.fetchState(ctx)
	if err != nil {
		return Plan{}, err
	}
	if len(state.collisions) > 0 {
		return Plan{}, collisionError(state.collisions)
	}

	plan := Plan{
		ShelfName:   p.cfg.Shelf,
		ShelfExists: state.shelf != nil,
	}

	// Books come from the layout: a subdirectory's name, or a loose file's
	// own title. A document with no book name predates the mapping rules, so
	// it falls back to the shelf name — which is also what an entirely flat
	// root produces, keeping v0.1 behaviour for the layout every existing
	// user has.
	bookNames := bookNamesFor(docs, p.cfg.Shelf)

	if state.shelf == nil {
		plan.Ops = append(plan.Ops, Op{
			Kind:   OpCreateShelf,
			Target: fmt.Sprintf("%q", p.cfg.Shelf),
			Shelf: &bookstack.ShelfInput{
				Name:        p.cfg.Shelf,
				Description: p.cfg.ShelfDescription,
				Tags:        managedTags(p.cfg.Repo),
			},
		})
	}

	for _, bookName := range bookNames {
		if state.books[bookName] == nil {
			plan.Ops = append(plan.Ops, Op{
				Kind:   OpCreateBook,
				Target: fmt.Sprintf("%q", bookName),
				Book: &bookstack.BookInput{
					Name: bookName,
					Tags: managedTags(p.cfg.Repo),
				},
			})
		}
	}

	plan.Ops = append(plan.Ops, p.pageOps(docs, state, p.cfg.Shelf)...)
	plan.Unmanaged = orphans(docs, state)

	// Pruning is the only irreversible thing shelfpress does, so it is opt-out
	// rather than implicit: with Prune false the orphans are still reported,
	// they simply produce no operations.
	if p.cfg.Prune {
		plan.Ops = append(plan.Ops, p.pruneOps(plan.Unmanaged, state, bookNames)...)
	}

	for _, bookName := range bookNames {
		if op, ok := p.shelfMembershipOp(state, bookName, state.books[bookName]); ok {
			plan.Ops = append(plan.Ops, op)
		}
	}

	return plan, nil
}

// ErrIdentityCollision is returned when two managed pages claim the same
// stored sp-source value, so shelfpress cannot tell which page belongs to
// which file.
//
// This happens when two repo-relative paths agree in their first
// MaxTagValueLen characters: BookStack truncates the tag value, and the two
// become indistinguishable. Guessing would silently publish one file's content
// over another's, so a sync stops and names both pages instead.
var ErrIdentityCollision = errors.New("sp-source identity collision")

// state is the BookStack content shelfpress already manages for this repo.
type state struct {
	shelf *bookstack.Shelf

	// books and pages are keyed by book name and source path respectively.
	// pages is keyed by the *stored* sp-source value — see storedSource.
	books map[string]*bookstack.Book
	pages map[string]bookstack.Page

	// collisions records stored sp-source values claimed by more than one
	// page. Identity cannot be resolved for these, so a sync refuses rather
	// than guessing.
	collisions []collision

	// booksByID and bookPageTotals exist for pruning, which has to know
	// whether removing a page leaves its book empty.
	//
	// booksByID holds the books on this repo's shelf — the only ones a prune
	// may ever remove. bookPageTotals counts *every* page in each of those
	// books, managed or not, because a book is only safe to delete when
	// nothing shelfpress is keeping remains in it.
	booksByID      map[int]bookstack.Book
	bookPageTotals map[int]int
}

// collision is one stored sp-source value held by several pages.
type collision struct {
	Source  string
	PageIDs []int
}

// fetchState reads everything the diff needs.
func (p *Planner) fetchState(ctx context.Context) (state, error) {
	s := state{
		books:          map[string]*bookstack.Book{},
		pages:          map[string]bookstack.Page{},
		booksByID:      map[int]bookstack.Book{},
		bookPageTotals: map[int]int{},
	}

	shelves, err := p.client.ListShelves(ctx, nil)
	if err != nil {
		return state{}, fmt.Errorf("listing shelves: %w", err)
	}
	for _, shelf := range shelves {
		if shelf.Name != p.cfg.Shelf {
			continue
		}

		// The list response omits the shelf's books, exactly as it omits
		// tags and as /api/search omits page bodies. Reading membership
		// from the list would find the book missing every time and
		// re-write the shelf on every run — the same defect as #22, one
		// level up. The detail endpoint is the only source for `books`.
		detail, err := p.client.GetShelf(ctx, shelf.ID)
		if err != nil {
			return state{}, fmt.Errorf("reading shelf %d (%s): %w", shelf.ID, shelf.Name, err)
		}
		s.shelf = &detail
		break
	}

	books, err := p.client.ListBooks(ctx, nil)
	if err != nil {
		return state{}, fmt.Errorf("listing books: %w", err)
	}
	for i, book := range books {
		// Books listed by the API carry no tags, so ownership is confirmed
		// against the shelf's own book list below.
		if _, taken := s.books[book.Name]; !taken {
			s.books[book.Name] = &books[i]
		}
	}

	// Books on the target shelf are the only ones a prune may ever remove.
	// A book's tags are not available from any list response, so shelfpress
	// cannot prove from here that it created a given book; being on this
	// repo's shelf, and holding nothing but this repo's pages, is the
	// strongest claim available. pruneOps requires both.
	if s.shelf != nil {
		for _, book := range s.shelf.Books {
			s.booksByID[book.ID] = book

			// Every page in the book, not just the managed ones. List
			// responses omit tags and bodies, which is fine here: only the
			// count matters.
			pages, err := p.client.ListPages(ctx, bookstack.Filter{
				"filter[book_id]": strconv.Itoa(book.ID),
			})
			if err != nil {
				return state{}, fmt.Errorf("listing pages in book %d (%s): %w", book.ID, book.Name, err)
			}
			s.bookPageTotals[book.ID] = len(pages)
		}
	}

	// Pages are found by tag: list responses omit tags entirely, so the
	// search endpoint is the only way to recover sp-source in one request.
	managed, err := p.client.SearchPagesByTag(ctx, TagRepo, p.cfg.Repo)
	if err != nil {
		return state{}, fmt.Errorf("searching managed pages: %w", err)
	}

	for _, page := range managed {
		if !isManaged(page.Tags, p.cfg.Repo) {
			continue
		}
		source, ok := page.Tags.Get(TagSource)
		if !ok || source == "" {
			continue
		}

		// Search results carry tags but no body, so the stored markdown has
		// to be fetched per page before it can be compared. Skipping this
		// makes every page look changed on every run, which defeats
		// idempotency entirely.
		detail, err := p.client.GetPage(ctx, page.ID)
		if err != nil {
			return state{}, fmt.Errorf("reading page %d (%s): %w", page.ID, source, err)
		}
		detail.Tags = page.Tags

		// Keyed on the value BookStack stored, which is what a document's
		// path has to be normalised to before it can be matched. See
		// storedSource.
		if existing, clash := s.pages[source]; clash {
			s.collisions = append(s.collisions, collision{
				Source:  source,
				PageIDs: []int{existing.ID, detail.ID},
			})
			continue
		}
		s.pages[source] = detail
	}

	return s, nil
}

// pageOps produces the create and update operations for the scanned documents.
func (p *Planner) pageOps(docs []scan.Document, s state, fallbackBook string) []Op {
	ops := make([]Op, 0, len(docs))

	for _, doc := range docs {
		bookName := bookNameOf(doc, fallbackBook)
		existing, found := s.pages[storedSource(doc.SourcePath)]
		input := &bookstack.PageInput{
			Name:     doc.Title,
			Markdown: doc.Body,
			Priority: doc.Priority,
			Tags:     pageTags(p.cfg.Repo, doc.SourcePath),
		}

		if !found {
			ops = append(ops, Op{
				Kind:     OpCreatePage,
				Target:   fmt.Sprintf("%q", doc.Title),
				Detail:   "from " + doc.SourcePath,
				BookName: bookName,
				Page:     input,
			})
			continue
		}

		reason, differs := pageDiffers(existing, doc)
		if !differs {
			continue
		}
		ops = append(ops, Op{
			Kind:     OpUpdatePage,
			Target:   fmt.Sprintf("%q", doc.Title),
			Detail:   reason,
			ID:       existing.ID,
			BookName: bookName,
			Page:     input,
		})
	}
	return ops
}

// pageDiffers reports whether a page needs updating, and why.
//
// Returning false for an unchanged page is what makes a no-op run issue no
// writes at all.
func pageDiffers(existing bookstack.Page, doc scan.Document) (string, bool) {
	var reasons []string

	// Compared in the form BookStack stores: it trims and truncates a title,
	// so a document whose title exceeds MaxFieldLen would otherwise report
	// "title changed" on every run (#38).
	if existing.Name != storedTitle(doc.Title) {
		reasons = append(reasons, "title changed")
	}
	if normaliseBody(existing.Markdown) != normaliseBody(doc.Body) {
		reasons = append(reasons, "body changed")
	}
	if existing.Priority != doc.Priority {
		reasons = append(reasons, "order changed")
	}
	if len(reasons) == 0 {
		return "", false
	}
	return strings.Join(reasons, ", "), true
}

// normaliseBody makes markdown comparable across a BookStack round trip.
//
// Verified against a live instance (see test/integration): BookStack returns
// the markdown it was given, except that it strips leading and trailing blank
// lines. Interior content — trailing spaces on a line, CRLF endings, tabs,
// fenced blocks — survives verbatim.
//
// Both ends matter. Stripping frontmatter leaves a leading newline where it
// was, which BookStack drops on store; comparing without trimming the left
// side makes every document with frontmatter — every MADR record — look
// changed on every run.
func normaliseBody(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")

	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

// orphans lists managed pages whose source file is no longer present.
func orphans(docs []scan.Document, s state) []Orphan {
	if len(s.pages) == 0 {
		return nil
	}

	// Keyed on the stored form, matching s.pages: comparing full paths
	// against truncated stored values reports every long-path page as
	// orphaned, which pruning (v0.3) would act on by deleting a page whose
	// file is still present.
	present := make(map[string]struct{}, len(docs))
	for _, doc := range docs {
		present[storedSource(doc.SourcePath)] = struct{}{}
	}

	var out []Orphan
	for source, page := range s.pages {
		if _, ok := present[source]; ok {
			continue
		}
		out = append(out, Orphan{
			PageID:     page.ID,
			Title:      page.Name,
			SourcePath: source,
			BookID:     page.BookID,
		})
	}

	// Map iteration is random; sort so reports and tests are stable.
	sortOrphans(out)
	return out
}

// shelfMembershipOp returns an operation adding the book to the shelf, when
// that is not already the case.
func (p *Planner) shelfMembershipOp(s state, bookName string, book *bookstack.Book) (Op, bool) {
	// A shelf being created always needs its membership set afterwards,
	// because the book may not exist yet either.
	if s.shelf == nil {
		return Op{
			Kind:     OpUpdateShelfBooks,
			Target:   fmt.Sprintf("%q", p.cfg.Shelf),
			Detail:   "onto the shelf",
			BookName: bookName,
		}, true
	}

	if book != nil {
		for _, shelved := range s.shelf.Books {
			if shelved.ID == book.ID {
				return Op{}, false
			}
		}
	}

	return Op{
		Kind:     OpUpdateShelfBooks,
		Target:   fmt.Sprintf("%q", p.cfg.Shelf),
		Detail:   "onto the shelf",
		ID:       s.shelf.ID,
		BookName: bookName,
	}, true
}

// collisionError renders every colliding sp-source value, so the user can see
// which pages are involved rather than being told only that something clashed.
func collisionError(cs []collision) error {
	sort.Slice(cs, func(i, j int) bool { return cs[i].Source < cs[j].Source })

	var b strings.Builder
	for _, c := range cs {
		fmt.Fprintf(&b, "\n  %q is claimed by pages %v", c.Source, c.PageIDs)
	}
	return fmt.Errorf("%w: two files share one identity because BookStack truncates "+
		"sp-source at %d characters.%s\n  Shorten the paths, or delete the duplicate pages in BookStack",
		ErrIdentityCollision, MaxTagValueLen, b.String())
}

// bookNameOf returns the book a document belongs to, falling back to the
// shelf name when the layout gave it none.
//
// Normalised with storedTitle for the same reason page titles are: BookStack
// trims and truncates a book name, so a name longer than MaxFieldLen would be
// planned in one form and stored in another. The applier resolves books by
// name, so the mismatch means a create-page that cannot find the book it was
// just told to use — which is exactly what a loose file with a 219-character
// title produced, since its book is named from its title.
func bookNameOf(doc scan.Document, fallback string) string {
	if doc.BookName != "" {
		return storedTitle(doc.BookName)
	}
	return storedTitle(fallback)
}

// bookNamesFor lists the books a set of documents needs, in a stable order so
// plans do not reshuffle between runs.
func bookNamesFor(docs []scan.Document, fallback string) []string {
	seen := make(map[string]struct{}, len(docs))
	var names []string
	for _, doc := range docs {
		name := bookNameOf(doc, fallback)
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// pruneOps turns orphaned pages into deletions, and removes any book they
// leave empty.
//
// Everything here comes from state.pages, which fetchState populated only with
// content that passed the isManaged gate for this repo. That is what keeps
// CLAUDE.md rule 3 intact: untagged content, and content belonging to another
// repo, never reaches this function. Nothing in here re-derives what to delete
// from a title, a name, or a book's contents.
func (p *Planner) pruneOps(orphaned []Orphan, s state, keep []string) []Op {
	if len(orphaned) == 0 {
		return nil
	}

	ops := make([]Op, 0, len(orphaned)+1)

	// Pages first: a book cannot be removed while it still holds content.
	deletedFromBook := make(map[int]int, len(orphaned))
	for _, o := range orphaned {
		ops = append(ops, Op{
			Kind:   OpDeletePage,
			Target: fmt.Sprintf("%q", o.Title),
			Detail: "was " + o.SourcePath,
			ID:     o.PageID,
		})
		deletedFromBook[o.BookID]++
	}

	// A book goes only when every page shelfpress knows about in it is being
	// deleted, and the layout no longer calls for the book at all.
	keeping := make(map[string]struct{}, len(keep))
	for _, name := range keep {
		keeping[name] = struct{}{}
	}

	for _, book := range s.booksByID {
		if _, wanted := keeping[book.Name]; wanted {
			continue
		}

		// Emptiness is decided from the book's *actual* contents, not from
		// the managed pages shelfpress happens to know about. A book holding
		// one managed orphan plus one hand-written page has a managed count
		// of 1 and a real count of 2: deleting it because the managed count
		// matched would destroy content shelfpress does not own, which is
		// precisely what rule 3 forbids. A unit test caught exactly that.
		total, known := s.bookPageTotals[book.ID]
		if !known || total != deletedFromBook[book.ID] {
			// Something shelfpress is not deleting remains, or its contents
			// could not be read. Leave the book: an empty book is untidy,
			// deleting someone else's content is not.
			continue
		}
		ops = append(ops, Op{
			Kind:   OpDeleteBook,
			Target: fmt.Sprintf("%q", book.Name),
			Detail: "no pages left",
			ID:     book.ID,
		})
	}

	sortDeleteBooks(ops)
	return ops
}

// sortDeleteBooks orders book deletions by target so plans are stable; map
// iteration over books would otherwise reshuffle them between runs.
func sortDeleteBooks(ops []Op) {
	sort.SliceStable(ops, func(i, j int) bool {
		if ops[i].Kind != ops[j].Kind {
			return ops[i].Kind == OpDeletePage
		}
		if ops[i].Kind == OpDeleteBook {
			return ops[i].Target < ops[j].Target
		}
		return false
	})
}
