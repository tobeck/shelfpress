package sync

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tobeck/shelfpress/internal/bookstack"
	"github.com/tobeck/shelfpress/internal/config"
	"github.com/tobeck/shelfpress/internal/scan"
)

const (
	testRepo  = "tobeck/shelfpress"
	testShelf = "shelfpress"
)

func testConfig() config.Config {
	return config.Config{
		Shelf: testShelf,
		Repo:  testRepo,
		Root:  "docs/decisions",
	}
}

// doc builds a scanned document.
func doc(source, title, body string, priority int) scan.Document {
	return scan.Document{SourcePath: source, Title: title, Body: body, Priority: priority}
}

// docIn is doc with an explicit book, as scan produces for a file inside a
// subdirectory.
func docIn(book, source, title, body string, priority int) scan.Document {
	d := doc(source, title, body, priority)
	d.BookName = book
	return d
}

// kinds lists the operation kinds in a plan, in order.
func kinds(p Plan) []OpKind {
	out := make([]OpKind, len(p.Ops))
	for i, op := range p.Ops {
		out[i] = op.Kind
	}
	return out
}

func sameKinds(got []OpKind, want ...OpKind) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestPlanEmptyBookStack(t *testing.T) {
	f := newFake()
	docs := []scan.Document{
		doc("docs/decisions/0001-use-quarkus.md", "Use Quarkus", "# Use Quarkus\n", 1),
		doc("docs/decisions/0002-use-kafka.md", "Use Kafka", "# Use Kafka\n", 2),
	}

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	got := kinds(plan)
	want := []OpKind{OpCreateShelf, OpCreateBook, OpCreatePage, OpCreatePage, OpUpdateShelfBooks}
	if !sameKinds(got, want...) {
		t.Fatalf("ops = %v, want %v", got, want)
	}
	if plan.ShelfExists {
		t.Error("ShelfExists = true, want false for an empty instance")
	}

	// Planning must not write anything.
	if len(f.writes) != 0 {
		t.Errorf("planner performed writes: %v", f.writes)
	}
}

func TestPlanIsIdempotent(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)
	f.withPage(book.ID, "Use Quarkus", "docs/decisions/0001-use-quarkus.md", "# Use Quarkus\n", 1)

	docs := []scan.Document{
		doc("docs/decisions/0001-use-quarkus.md", "Use Quarkus", "# Use Quarkus\n", 1),
	}

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	if !plan.IsEmpty() {
		t.Errorf("plan is not empty: %v", plan.Ops)
	}
	if plan.Count() != 0 {
		t.Errorf("Count() = %d, want 0", plan.Count())
	}
}

func TestPlanDetectsChanges(t *testing.T) {
	const source = "docs/decisions/0001-x.md"

	tests := []struct {
		name       string
		existing   func(*fakeClient, int) bookstack.Page
		document   scan.Document
		wantUpdate bool
		wantReason string
	}{
		{
			name: "identical",
			existing: func(f *fakeClient, book int) bookstack.Page {
				return f.withPage(book, "Title", source, "body\n", 1)
			},
			document:   doc(source, "Title", "body\n", 1),
			wantUpdate: false,
		},
		{
			name: "title changed",
			existing: func(f *fakeClient, book int) bookstack.Page {
				return f.withPage(book, "Old Title", source, "body\n", 1)
			},
			document:   doc(source, "New Title", "body\n", 1),
			wantUpdate: true,
			wantReason: "title changed",
		},
		{
			name: "body changed",
			existing: func(f *fakeClient, book int) bookstack.Page {
				return f.withPage(book, "Title", source, "old body\n", 1)
			},
			document:   doc(source, "Title", "new body\n", 1),
			wantUpdate: true,
			wantReason: "body changed",
		},
		{
			name: "priority changed",
			existing: func(f *fakeClient, book int) bookstack.Page {
				return f.withPage(book, "Title", source, "body\n", 1)
			},
			document:   doc(source, "Title", "body\n", 5),
			wantUpdate: true,
			wantReason: "order changed",
		},
		{
			name: "trailing newline only",
			existing: func(f *fakeClient, book int) bookstack.Page {
				return f.withPage(book, "Title", source, "body", 1)
			},
			document:   doc(source, "Title", "body\n\n", 1),
			wantUpdate: false,
		},
		{
			name: "CRLF versus LF",
			existing: func(f *fakeClient, book int) bookstack.Page {
				return f.withPage(book, "Title", source, "line one\nline two\n", 1)
			},
			document:   doc(source, "Title", "line one\r\nline two\r\n", 1),
			wantUpdate: false,
		},
		{
			name: "trailing spaces on a line",
			existing: func(f *fakeClient, book int) bookstack.Page {
				return f.withPage(book, "Title", source, "body\n", 1)
			},
			document:   doc(source, "Title", "body   \n", 1),
			wantUpdate: false,
		},
		{
			name: "leading whitespace is significant",
			existing: func(f *fakeClient, book int) bookstack.Page {
				return f.withPage(book, "Title", source, "body\n", 1)
			},
			document:   doc(source, "Title", "    body\n", 1),
			wantUpdate: true,
			wantReason: "body changed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake()
			book := f.withBook(testShelf)
			f.withShelf(testShelf, book)
			tt.existing(f, book.ID)

			plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), []scan.Document{tt.document})
			if err != nil {
				t.Fatalf("Plan() error = %v", err)
			}

			if !tt.wantUpdate {
				if !plan.IsEmpty() {
					t.Fatalf("expected no changes, got %v", plan.Ops)
				}
				return
			}

			if len(plan.Ops) != 1 || plan.Ops[0].Kind != OpUpdatePage {
				t.Fatalf("ops = %v, want a single update-page", kinds(plan))
			}
			if !strings.Contains(plan.Ops[0].Detail, tt.wantReason) {
				t.Errorf("Detail = %q, want it to mention %q", plan.Ops[0].Detail, tt.wantReason)
			}
		})
	}
}

func TestPlanIgnoresUnmanagedContent(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)

	// Hand-authored pages, and a page managed for a different repository.
	f.withUntaggedPage(book.ID, "Hand Written", nil)
	f.withUntaggedPage(book.ID, "Someone Else's", bookstack.Tags{
		{Name: TagManagedBy, Value: ManagedByValue},
		{Name: TagRepo, Value: "other/repo"},
		{Name: TagSource, Value: "docs/decisions/0001-x.md"},
	})

	// The repo has a file at the same source path the other repo claims.
	docs := []scan.Document{doc("docs/decisions/0001-x.md", "Mine", "body\n", 1)}

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	for _, op := range plan.Ops {
		if op.Kind == OpUpdatePage {
			t.Errorf("planned an update against unmanaged content: %v", op)
		}
	}
	// It must create its own page rather than adopt the other repo's.
	if len(plan.Ops) != 1 || plan.Ops[0].Kind != OpCreatePage {
		t.Errorf("ops = %v, want a single create-page", kinds(plan))
	}
	if len(plan.Unmanaged) != 0 {
		t.Errorf("Unmanaged = %v, want empty — another repo's pages are not our orphans", plan.Unmanaged)
	}
}

func TestPlanReportsOrphans(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)
	f.withPage(book.ID, "Kept", "docs/decisions/0001-kept.md", "body\n", 1)
	f.withPage(book.ID, "Removed", "docs/decisions/0002-removed.md", "body\n", 2)
	f.withPage(book.ID, "Also Removed", "docs/decisions/0003-gone.md", "body\n", 3)

	docs := []scan.Document{doc("docs/decisions/0001-kept.md", "Kept", "body\n", 1)}

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	if len(plan.Unmanaged) != 2 {
		t.Fatalf("Unmanaged = %v, want 2 orphans", plan.Unmanaged)
	}
	// Sorted by source path for stable reporting.
	if plan.Unmanaged[0].SourcePath != "docs/decisions/0002-removed.md" {
		t.Errorf("orphans are not sorted: %v", plan.Unmanaged)
	}

	// v0.1 reports orphans but must not plan deletions.
	for _, op := range plan.Ops {
		if strings.Contains(string(op.Kind), "delete") {
			t.Errorf("planned a delete in v0.1: %v", op)
		}
	}
}

func TestPlanExistingShelfAndBook(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)

	docs := []scan.Document{doc("docs/decisions/0001-x.md", "X", "body\n", 1)}

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	if !plan.ShelfExists {
		t.Error("ShelfExists = false, want true")
	}
	// Only the page is missing; the shelf already holds the book.
	if got := kinds(plan); !sameKinds(got, OpCreatePage) {
		t.Errorf("ops = %v, want only create-page", got)
	}
}

func TestPlanBookNotOnShelf(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	// Shelf exists but does not contain the book.
	f.withShelf(testShelf)

	docs := []scan.Document{doc("docs/decisions/0001-x.md", "X", "body\n", 1)}

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	var found bool
	for _, op := range plan.Ops {
		if op.Kind == OpUpdateShelfBooks {
			found = true
			if op.BookName != book.Name {
				t.Errorf("BookName = %q, want %q", op.BookName, book.Name)
			}
		}
	}
	if !found {
		t.Errorf("ops = %v, want shelf membership to be updated", kinds(plan))
	}
}

func TestPlanOrdersOperations(t *testing.T) {
	f := newFake()
	docs := []scan.Document{doc("docs/decisions/0001-x.md", "X", "body\n", 1)}

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	// A page cannot be created before its book, nor a book shelved before
	// the shelf exists.
	order := map[OpKind]int{}
	for i, op := range plan.Ops {
		if _, seen := order[op.Kind]; !seen {
			order[op.Kind] = i
		}
	}
	if order[OpCreateShelf] > order[OpCreateBook] {
		t.Error("shelf must be created before the book")
	}
	if order[OpCreateBook] > order[OpCreatePage] {
		t.Error("book must be created before its pages")
	}
	if order[OpUpdateShelfBooks] < order[OpCreateBook] {
		t.Error("shelf membership must be set after the book exists")
	}
}

func TestPlanTagsCreatedContent(t *testing.T) {
	f := newFake()
	docs := []scan.Document{doc("docs/decisions/0001-x.md", "X", "body\n", 1)}

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	for _, op := range plan.Ops {
		var tags bookstack.Tags
		switch {
		case op.Shelf != nil:
			tags = op.Shelf.Tags
		case op.Book != nil:
			tags = op.Book.Tags
		case op.Page != nil:
			tags = op.Page.Tags
		default:
			continue
		}

		if v, ok := tags.Get(TagManagedBy); !ok || v != ManagedByValue {
			t.Errorf("%s: missing %s tag", op.Kind, TagManagedBy)
		}
		if v, ok := tags.Get(TagRepo); !ok || v != testRepo {
			t.Errorf("%s: missing or wrong %s tag", op.Kind, TagRepo)
		}
		if op.Page != nil {
			if v, ok := tags.Get(TagSource); !ok || v != "docs/decisions/0001-x.md" {
				t.Errorf("page: %s = %q, want the source path", TagSource, v)
			}
		}
	}
}

func TestPlanNoDocuments(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), nil)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if !plan.IsEmpty() {
		t.Errorf("plan = %v, want empty for an empty docs tree", plan.Ops)
	}
}

func TestPlanPropagatesErrors(t *testing.T) {
	sentinel := errors.New("boom")

	tests := []struct {
		name   string
		set    func(*fakeClient)
		detail string
	}{
		{name: "shelves", set: func(f *fakeClient) { f.errListShelves = sentinel }, detail: "listing shelves"},
		{name: "books", set: func(f *fakeClient) { f.errListBooks = sentinel }, detail: "listing books"},
		{name: "search", set: func(f *fakeClient) { f.errSearch = sentinel }, detail: "searching managed pages"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake()
			tt.set(f)

			_, err := NewPlanner(f, testConfig()).Plan(context.Background(), nil)
			if !errors.Is(err, sentinel) {
				t.Fatalf("error = %v, want it to wrap the client error", err)
			}
			if !strings.Contains(err.Error(), tt.detail) {
				t.Errorf("error = %v, want it to mention %q", err, tt.detail)
			}
		})
	}
}

func TestSummary(t *testing.T) {
	p := Plan{Ops: []Op{
		{Kind: OpCreatePage}, {Kind: OpCreatePage}, {Kind: OpUpdatePage},
	}}

	got := p.Summary()
	if got[OpCreatePage] != 2 {
		t.Errorf("create-page = %d, want 2", got[OpCreatePage])
	}
	if got[OpUpdatePage] != 1 {
		t.Errorf("update-page = %d, want 1", got[OpUpdatePage])
	}
	if p.Count() != 3 {
		t.Errorf("Count() = %d, want 3", p.Count())
	}
}

func TestNormaliseBody(t *testing.T) {
	tests := []struct {
		name string
		a    string
		b    string
		same bool
	}{
		{name: "identical", a: "x\n", b: "x\n", same: true},
		{name: "CRLF versus LF", a: "x\r\ny\n", b: "x\ny\n", same: true},
		{name: "bare CR", a: "x\ry\n", b: "x\ny\n", same: true},
		{name: "trailing newlines", a: "x", b: "x\n\n\n", same: true},
		{name: "trailing spaces", a: "x   \ny\n", b: "x\ny\n", same: true},
		{name: "trailing tabs", a: "x\t\n", b: "x\n", same: true},
		{name: "leading spaces differ", a: "  x\n", b: "x\n", same: false},
		{name: "content differs", a: "x\n", b: "y\n", same: false},
		{name: "blank line in the middle matters", a: "x\n\ny\n", b: "x\ny\n", same: false},
		{name: "both empty", a: "", b: "\n", same: true},

		// Stripping frontmatter leaves a leading newline where it was, and
		// BookStack drops it on store. Without trimming the left side,
		// every document with frontmatter — every MADR record — looks
		// changed on every run. Verified against a live instance; see
		// test/integration/idempotency_test.go.
		{name: "leading newline from stripped frontmatter", a: "\n# T\n\nbody\n", b: "# T\n\nbody", same: true},
		{name: "several leading newlines", a: "\n\n\n# T\n", b: "# T", same: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normaliseBody(tt.a) == normaliseBody(tt.b); got != tt.same {
				t.Errorf("normalise(%q)==normalise(%q) = %t, want %t", tt.a, tt.b, got, tt.same)
			}
		})
	}
}

// TestStoredSource pins the normalisation identity comparisons depend on.
func TestStoredSource(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		wantLen int
		same    bool
	}{
		{"short path is unchanged", "docs/decisions/0001-x.md", 24, true},
		{"exactly at the limit", strings.Repeat("a", MaxTagValueLen), MaxTagValueLen, true},
		{"one over is truncated", strings.Repeat("a", MaxTagValueLen+1), MaxTagValueLen, false},
		{"far over is truncated", strings.Repeat("a", 400), MaxTagValueLen, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := storedSource(tt.path)
			if len([]rune(got)) != tt.wantLen {
				t.Errorf("storedSource(%d chars) is %d chars, want %d",
					len([]rune(tt.path)), len([]rune(got)), tt.wantLen)
			}
			if (got == tt.path) != tt.same {
				t.Errorf("storedSource unchanged = %v, want %v", got == tt.path, tt.same)
			}
		})
	}

	t.Run("truncation is rune-aware", func(t *testing.T) {
		// Byte-slicing would split a multi-byte character and produce a key
		// that never matches what BookStack returns.
		path := strings.Repeat("é", MaxTagValueLen+10)
		got := storedSource(path)
		if len([]rune(got)) != MaxTagValueLen {
			t.Errorf("got %d runes, want %d", len([]rune(got)), MaxTagValueLen)
		}
		if !utf8.ValidString(got) {
			t.Errorf("storedSource produced invalid UTF-8: %q", got)
		}
	})
}

// TestLongPathIsIdempotent is the regression for #39.
//
// A document whose path exceeds the tag-value limit used to be re-created and
// simultaneously reported as orphaned on every run: the planner keyed its map
// on the value BookStack stored (truncated) but looked up the document's full
// path. With pruning (v0.3) that would have deleted a page whose file still
// existed.
func TestLongPathIsIdempotent(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)

	long := "docs/" + strings.Repeat("x", 200) + "/alpha.md"
	docs := []scan.Document{doc(long, "Alpha", "body", 1)}

	first, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("first Plan() error = %v", err)
	}
	if _, err := NewApplier(f).Apply(context.Background(), first); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	second, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("second Plan() error = %v", err)
	}
	if !second.IsEmpty() {
		t.Errorf("second plan is not empty: %v", kinds(second))
	}
	if len(second.Unmanaged) != 0 {
		t.Errorf("page reported as orphaned though its file is present: %+v\n"+
			"Pruning would delete a live file's page.", second.Unmanaged)
	}
}

// TestIdentityCollisionIsRefused covers the case normalisation cannot fix: two
// files whose paths agree within the truncation limit are genuinely
// indistinguishable in BookStack, so a sync must stop rather than guess.
func TestIdentityCollisionIsRefused(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)

	// Both store the same truncated sp-source.
	shared := "docs/" + strings.Repeat("y", MaxTagValueLen-len("docs/"))
	f.withPage(book.ID, "Alpha", shared+"/alpha.md", "body", 1)
	f.withPage(book.ID, "Bravo", shared+"/bravo.md", "body", 2)

	_, err := NewPlanner(f, testConfig()).Plan(context.Background(),
		[]scan.Document{doc(shared+"/alpha.md", "Alpha", "body", 1)})

	if !errors.Is(err, ErrIdentityCollision) {
		t.Fatalf("Plan() error = %v, want ErrIdentityCollision", err)
	}
	// The message must name the pages, or the user cannot act on it.
	if !strings.Contains(err.Error(), "claimed by pages") {
		t.Errorf("error does not identify the pages: %v", err)
	}
}

// TestStoredTitle pins the normalisation title comparisons depend on.
func TestStoredTitle(t *testing.T) {
	tests := []struct {
		name  string
		title string
		want  string
	}{
		{"short title is unchanged", "Use Quarkus", "Use Quarkus"},
		{"surrounding whitespace is trimmed", "  Use Quarkus\t", "Use Quarkus"},
		{"interior whitespace survives", "Use\tQuarkus", "Use\tQuarkus"},
		{"exactly at the limit", strings.Repeat("T", MaxFieldLen), strings.Repeat("T", MaxFieldLen)},
		{"one over is truncated", strings.Repeat("T", MaxFieldLen+1), strings.Repeat("T", MaxFieldLen)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := storedTitle(tt.title); got != tt.want {
				t.Errorf("storedTitle(%q) = %q, want %q", tt.title, got, tt.want)
			}
		})
	}

	t.Run("truncation is rune-aware", func(t *testing.T) {
		got := storedTitle(strings.Repeat("é", MaxFieldLen+10))
		if len([]rune(got)) != MaxFieldLen {
			t.Errorf("got %d runes, want %d", len([]rune(got)), MaxFieldLen)
		}
		if !utf8.ValidString(got) {
			t.Errorf("produced invalid UTF-8: %q", got)
		}
	})
}

// TestLongTitleIsIdempotent is the regression for #38.
//
// BookStack truncates a stored title at MaxFieldLen. The planner compared the
// document's full title against the truncated one, so they never matched and
// "title changed" was emitted on every run — a rule 5 violation.
func TestLongTitleIsIdempotent(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)

	// In the silent-truncation band: past MaxFieldLen but under BookStack's
	// 255-character validation limit, which rejects rather than truncates.
	long := strings.Repeat("Decision ", 24) + "End"
	if n := len([]rune(long)); n <= MaxFieldLen || n >= 256 {
		t.Fatalf("fixture title must be between %d and 255 characters, got %d", MaxFieldLen+1, n)
	}

	docs := []scan.Document{doc("docs/decisions/0001-x.md", long, "body", 1)}

	first, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("first Plan() error = %v", err)
	}
	if _, err := NewApplier(f).Apply(context.Background(), first); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	second, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("second Plan() error = %v", err)
	}
	if !second.IsEmpty() {
		t.Errorf("second plan is not empty: %v", kinds(second))
	}
}

// TestChangedLongTitleStillUpdatesOnce guards the other direction: the fix must
// not make long titles un-updatable. Two titles sharing their first MaxFieldLen
// characters are indistinguishable to BookStack and correctly produce no
// update; a change visible within the limit must produce exactly one.
func TestChangedLongTitleStillUpdatesOnce(t *testing.T) {
	prefix := strings.Repeat("A", MaxFieldLen-5)

	tests := []struct {
		name    string
		stored  string
		updated string
		wantOps int
	}{
		{
			name:    "change inside the limit updates once",
			stored:  prefix + "aaaaaaaaaa",
			updated: prefix + "zzzzzzzzzz",
			wantOps: 1,
		},
		{
			name:    "change only beyond the limit is invisible to BookStack",
			stored:  prefix + "aaaaa" + strings.Repeat("x", 40),
			updated: prefix + "aaaaa" + strings.Repeat("y", 40),
			wantOps: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake()
			book := f.withBook(testShelf)
			f.withShelf(testShelf, book)
			f.withPage(book.ID, tt.stored, "docs/decisions/0001-x.md", "body", 1)

			plan, err := NewPlanner(f, testConfig()).Plan(context.Background(),
				[]scan.Document{doc("docs/decisions/0001-x.md", tt.updated, "body", 1)})
			if err != nil {
				t.Fatalf("Plan() error = %v", err)
			}
			if got := len(plan.Ops); got != tt.wantOps {
				t.Errorf("got %d ops %v, want %d", got, kinds(plan), tt.wantOps)
			}
		})
	}
}

// TestPlanCreatesOneBookPerLayoutBook covers the planner half of #43: several
// books in one run, each created once and each shelved.
func TestPlanCreatesOneBookPerLayoutBook(t *testing.T) {
	f := newFake()

	docs := []scan.Document{
		docIn("Backend", "docs/backend/0001-quarkus.md", "Use Quarkus", "body", 1),
		docIn("Backend", "docs/backend/0002-kafka.md", "Use Kafka", "body", 2),
		docIn("Ui", "docs/ui/0001-vue.md", "Use VueJS", "body", 1),
	}

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	var created []string
	shelved := 0
	for _, op := range plan.Ops {
		switch op.Kind {
		case OpCreateBook:
			created = append(created, op.Book.Name)
		case OpUpdateShelfBooks:
			shelved++
		}
	}

	want := []string{"Backend", "Ui"}
	if len(created) != len(want) {
		t.Fatalf("created books %v, want %v", created, want)
	}
	for i := range want {
		if created[i] != want[i] {
			t.Errorf("created books %v, want %v (stable, sorted order)", created, want)
		}
	}
	if shelved != len(want) {
		t.Errorf("got %d shelf-membership ops, want one per book (%d)", shelved, len(want))
	}

	// Each page must land in its own book, not all in the first one.
	for _, op := range plan.Ops {
		if op.Kind != OpCreatePage {
			continue
		}
		wantBook := "Backend"
		if strings.Contains(op.Detail, "/ui/") {
			wantBook = "Ui"
		}
		if op.BookName != wantBook {
			t.Errorf("page %s targets book %q, want %q", op.Detail, op.BookName, wantBook)
		}
	}
}

// TestPlanIsIdempotentAcrossBooks is rule 5 for the mapping change: a second
// sync of an unchanged mixed-layout tree must plan nothing, including no
// repeated book creation or shelf-membership write.
func TestPlanIsIdempotentAcrossBooks(t *testing.T) {
	f := newFake()

	docs := []scan.Document{
		docIn("Backend", "docs/backend/0001-quarkus.md", "Use Quarkus", "body", 1),
		docIn("Ui", "docs/ui/0001-vue.md", "Use VueJS", "body", 1),
		docIn("Top Level", "docs/0001-top.md", "Top Level", "body", 1),
	}

	first, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("first Plan() error = %v", err)
	}
	if _, err := NewApplier(f).Apply(context.Background(), first); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	second, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("second Plan() error = %v", err)
	}
	if !second.IsEmpty() {
		t.Errorf("second plan is not empty: %v", kinds(second))
	}
}

// TestPlanFallsBackToShelfBookForUnnamedDocs keeps the v0.1 flat-layout
// behaviour: documents with no book of their own go into a book named for the
// shelf, which is the layout every existing user has.
func TestPlanFallsBackToShelfBookForUnnamedDocs(t *testing.T) {
	f := newFake()

	docs := []scan.Document{doc("docs/decisions/0001-x.md", "X", "body", 1)}

	plan, err := NewPlanner(f, testConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	for _, op := range plan.Ops {
		if op.Kind == OpCreateBook && op.Book.Name != testShelf {
			t.Errorf("created book %q, want the shelf name %q", op.Book.Name, testShelf)
		}
		if op.Kind == OpCreatePage && op.BookName != testShelf {
			t.Errorf("page targets book %q, want the shelf name %q", op.BookName, testShelf)
		}
	}
}

// pruneConfig is testConfig with pruning enabled.
func pruneConfig() config.Config {
	cfg := testConfig()
	cfg.Prune = true
	return cfg
}

// TestPrunePlansDeleteForVanishedFile is the basic case: a managed page whose
// source file is gone becomes a delete.
func TestPrunePlansDeleteForVanishedFile(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)
	gone := f.withPage(book.ID, "Use Redis", "docs/decisions/0003-use-redis.md", "body", 3)
	kept := f.withPage(book.ID, "Use Kafka", "docs/decisions/0002-use-kafka.md", "body", 2)

	docs := []scan.Document{doc("docs/decisions/0002-use-kafka.md", "Use Kafka", "body", 2)}

	plan, err := NewPlanner(f, pruneConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	var deleted []int
	for _, op := range plan.Ops {
		if op.Kind == OpDeletePage {
			deleted = append(deleted, op.ID)
		}
	}

	if len(deleted) != 1 || deleted[0] != gone.ID {
		t.Fatalf("deleted pages %v, want only the vanished page %d", deleted, gone.ID)
	}
	for _, id := range deleted {
		if id == kept.ID {
			t.Errorf("planned deletion of page %d, whose file is still present", kept.ID)
		}
	}
}

// TestNoPruneLeavesOrphansAlone covers the opt-out: with pruning off a
// vanished file produces no operations, and is still reported.
func TestNoPruneLeavesOrphansAlone(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)
	f.withPage(book.ID, "Use Redis", "docs/decisions/0003-use-redis.md", "body", 3)

	cfg := testConfig() // Prune is false
	plan, err := NewPlanner(f, cfg).Plan(context.Background(), nil)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	for _, op := range plan.Ops {
		if op.Kind == OpDeletePage || op.Kind == OpDeleteBook {
			t.Errorf("planned %s with pruning disabled", op.Kind)
		}
	}
	if len(plan.Unmanaged) != 1 {
		t.Errorf("got %d orphans, want 1 — they must still be reported", len(plan.Unmanaged))
	}
}

// TestPruneNeverTouchesUnmanagedContent is CLAUDE.md rule 3, which is the
// property that makes default-on deletion defensible.
//
// Untagged content, and content managed for a different repo, must survive a
// prune — including when they sit in the same book as a page being deleted.
func TestPruneNeverTouchesUnmanagedContent(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)

	gone := f.withPage(book.ID, "Use Redis", "docs/decisions/0003-use-redis.md", "body", 3)
	handWritten := f.withUntaggedPage(book.ID, "Runbook", nil)
	foreign := f.withUntaggedPage(book.ID, "Other Repo Page", bookstack.Tags{
		{Name: TagManagedBy, Value: ManagedByValue},
		{Name: TagRepo, Value: "someone/else"},
		{Name: TagSource, Value: "docs/decisions/0001-theirs.md"},
	})

	plan, err := NewPlanner(f, pruneConfig()).Plan(context.Background(), nil)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if _, err := NewApplier(f).Apply(context.Background(), plan); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	deleted := f.deletedPages()
	if len(deleted) != 1 || deleted[0] != gone.ID {
		t.Fatalf("deleted pages %v, want only the managed orphan %d", deleted, gone.ID)
	}
	for _, protected := range []bookstack.Page{handWritten, foreign} {
		for _, id := range deleted {
			if id == protected.ID {
				t.Errorf("deleted page %d (%q), which shelfpress does not manage",
					protected.ID, protected.Name)
			}
		}
	}
}

// TestPruneDeletesBookOnlyWhenEmptied guards the book half: a book is removed
// when the prune empties it, and kept when anything shelfpress does not manage
// remains.
func TestPruneDeletesBookOnlyWhenEmptied(t *testing.T) {
	t.Run("book holding only the deleted page is removed", func(t *testing.T) {
		f := newFake()
		book := f.withBook("Retired")
		f.withShelf(testShelf, book)
		f.withPage(book.ID, "Old Decision", "docs/decisions/retired/0001-x.md", "body", 1)

		plan, err := NewPlanner(f, pruneConfig()).Plan(context.Background(), nil)
		if err != nil {
			t.Fatalf("Plan() error = %v", err)
		}
		if _, err := NewApplier(f).Apply(context.Background(), plan); err != nil {
			t.Fatalf("Apply() error = %v", err)
		}

		if got := f.deletedBooks(); len(got) != 1 || got[0] != book.ID {
			t.Errorf("deleted books %v, want only the emptied book %d", got, book.ID)
		}
	})

	t.Run("book still holding unmanaged content is kept", func(t *testing.T) {
		f := newFake()
		book := f.withBook("Shared")
		f.withShelf(testShelf, book)
		f.withPage(book.ID, "Old Decision", "docs/decisions/shared/0001-x.md", "body", 1)
		f.withUntaggedPage(book.ID, "Someone's Runbook", nil)

		plan, err := NewPlanner(f, pruneConfig()).Plan(context.Background(), nil)
		if err != nil {
			t.Fatalf("Plan() error = %v", err)
		}
		if _, err := NewApplier(f).Apply(context.Background(), plan); err != nil {
			t.Fatalf("Apply() error = %v", err)
		}

		if got := f.deletedBooks(); len(got) != 0 {
			t.Errorf("deleted books %v, want none — the book still holds content "+
				"shelfpress does not manage", got)
		}
	})
}

// TestPruneOrdersPagesBeforeBooks matters because BookStack cannot remove a
// book that still holds content.
func TestPruneOrdersPagesBeforeBooks(t *testing.T) {
	f := newFake()
	book := f.withBook("Retired")
	f.withShelf(testShelf, book)
	f.withPage(book.ID, "A", "docs/decisions/retired/0001-a.md", "body", 1)
	f.withPage(book.ID, "B", "docs/decisions/retired/0002-b.md", "body", 2)

	plan, err := NewPlanner(f, pruneConfig()).Plan(context.Background(), nil)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	lastPage, firstBook := -1, -1
	for i, op := range plan.Ops {
		switch op.Kind {
		case OpDeletePage:
			lastPage = i
		case OpDeleteBook:
			if firstBook == -1 {
				firstBook = i
			}
		}
	}

	if firstBook == -1 || lastPage == -1 {
		t.Fatalf("want both page and book deletions, got %v", kinds(plan))
	}
	if firstBook < lastPage {
		t.Errorf("book deletion at %d precedes a page deletion at %d: %v",
			firstBook, lastPage, kinds(plan))
	}
}

// TestPruneIsIdempotent: once the orphans are gone, a further sync plans
// nothing (rule 5).
func TestPruneIsIdempotent(t *testing.T) {
	f := newFake()
	book := f.withBook(testShelf)
	f.withShelf(testShelf, book)
	f.withPage(book.ID, "Use Redis", "docs/decisions/0003-use-redis.md", "body", 3)

	docs := []scan.Document{doc("docs/decisions/0002-use-kafka.md", "Use Kafka", "body", 2)}

	first, err := NewPlanner(f, pruneConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("first Plan() error = %v", err)
	}
	if _, err := NewApplier(f).Apply(context.Background(), first); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	second, err := NewPlanner(f, pruneConfig()).Plan(context.Background(), docs)
	if err != nil {
		t.Fatalf("second Plan() error = %v", err)
	}
	if !second.IsEmpty() {
		t.Errorf("second plan is not empty: %v", kinds(second))
	}
}
