//go:build integration

package integration

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/tobeck/shelfpress/internal/bookstack"
)

// These tests pin what BookStack does to the values shelfpress sends it.
//
// They are deliberately one level below the planner: a round trip through
// CreatePage + GetPage, asserting on what came back. Every assumption the
// design makes about markdown, tags, titles and priority was unverified
// against a real instance before this file existed, and #22 showed what one
// wrong assumption costs — a tool that rewrote every page on every run,
// through a unit suite at 91% coverage.
//
// Findings are recorded in docs/ARCHITECTURE.md with the BookStack version
// they were observed on. A failure here means BookStack changed behaviour, so
// read it as "re-verify the finding", not "the test is flaky".
//
// Observed on BookStack 26.09.3.

// maxFieldLen is the length at which BookStack silently truncates a title,
// a tag name and a tag value. Observed, not documented by BookStack: 191
// characters stored exactly, 192 truncated to 191.
const maxFieldLen = 191

// TestMarkdownRoundTrip pins what happens to a page body.
//
// The headline finding: BookStack trims whitespace from both ends of the
// stored markdown and preserves everything in between byte-for-byte. The
// leading half of that is what broke idempotency for every document with
// frontmatter (#28) — stripping frontmatter leaves a leading newline, and
// normaliseBody was trimming only the trailing end.
func TestMarkdownRoundTrip(t *testing.T) {
	client := newClient(t)
	bookID := scratchBook(t, client)

	tests := []struct {
		name string
		send string
		want string
	}{
		{"trailing newline", "line\n", "line"},
		{"multiple trailing newlines", "line\n\n\n", "line"},
		{"no trailing newline", "line", "line"},
		{"leading newline", "\nline\n", "line"},
		{"leading blank lines", "\n\n\nline\n", "line"},
		{"leading tab", "\tindented\n", "indented"},
		{"leading spaces", "    indented\n", "indented"},

		// Only the outer edges are trimmed. Indentation *inside* the body
		// survives, which is what keeps indented code blocks and nested
		// lists intact.
		{"indented code block survives", "para\n\n\tcode\n\nafter", "para\n\n\tcode\n\nafter"},
		{"four-space code block survives", "para\n\n    code\n\nafter", "para\n\n    code\n\nafter"},
		{"nested list indent survives", "- a\n  - b\n", "- a\n  - b"},
		{"internal blank lines survive", "a\n\n\nb\n", "a\n\n\nb"},
		{"trailing spaces within a line survive", "line   \nnext\n", "line   \nnext"},

		// CRLF is *not* normalised: the \r is stored as sent. A file with
		// Windows line endings therefore round-trips unchanged rather than
		// being rewritten on every sync.
		{"CRLF preserved", "a\r\nb\r\n", "a\r\nb"},
		{"bare CR preserved", "a\rb", "a\rb"},

		{"frontmatter left in body is not interpreted", "---\ntitle: X\n---\n\n# H\n", "---\ntitle: X\n---\n\n# H"},
		{"fenced code block", "```go\nfunc main() {}\n```\n", "```go\nfunc main() {}\n```"},
		{"unicode body", "café åäö 中文 — em dash\n", "café åäö 中文 — em dash"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored := storePage(t, client, bookstack.PageInput{
				BookID:   bookID,
				Name:     "md " + tt.name + " " + uniqueSuffix(t),
				Markdown: tt.send,
			})

			if stored.Markdown != tt.want {
				t.Errorf("markdown round trip:\n sent %q\n  got %q\n want %q",
					tt.send, stored.Markdown, tt.want)
			}
		})
	}
}

// TestEmptyBodyIsRejected pins that a body which trims to nothing is a 422,
// not an empty page.
//
// This matters because the planner sends whatever the file contains: an empty
// or whitespace-only markdown file would fail the sync rather than produce a
// blank page, so the error has to stay legible.
func TestEmptyBodyIsRejected(t *testing.T) {
	client := newClient(t)
	bookID := scratchBook(t, client)

	for _, body := range []string{"", "\n", "   \n\t\n"} {
		t.Run(strconv.Quote(body), func(t *testing.T) {
			_, err := client.CreatePage(testContext(t), bookstack.PageInput{
				BookID:   bookID,
				Name:     "empty body " + uniqueSuffix(t),
				Markdown: body,
			})
			if err == nil {
				t.Fatalf("CreatePage(markdown=%q) succeeded, want a validation error", body)
			}

			var apiErr *bookstack.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error is %T (%v), want *bookstack.APIError", err, err)
			}
			if apiErr.StatusCode != 422 {
				t.Errorf("status = %d, want 422 (BookStack treats a blank body as invalid)", apiErr.StatusCode)
			}
		})
	}
}

// TestTagRoundTrip pins tag preservation — the most load-bearing finding
// here, because sp-source carries a repo-relative path and is how a page is
// matched to a file (CLAUDE.md rules 2 and 3). If BookStack mangled a path in
// a tag value, identity would break silently and pages would orphan on
// rename.
//
// Good news: names and values survive verbatim, case included, slashes and
// spaces included.
func TestTagRoundTrip(t *testing.T) {
	client := newClient(t)
	bookID := scratchBook(t, client)

	sent := bookstack.Tags{
		{Name: "sp-source", Value: "docs/decisions/0001-use-quarkus.md"},
		{Name: "MiXeD-CaSe", Value: "UPPER lower MiXeD"},
		{Name: "with space", Value: "a b  c"},
		{Name: "unicode", Value: "café åäö 中文"},
		{Name: "zz-last", Value: "1"},
		{Name: "aa-first", Value: "2"},
	}

	stored := storePage(t, client, bookstack.PageInput{
		BookID:   bookID,
		Name:     "tag round trip " + uniqueSuffix(t),
		Markdown: "body\n",
		Tags:     sent,
	})

	if len(stored.Tags) != len(sent) {
		t.Fatalf("got %d tags, want %d: %v", len(stored.Tags), len(sent), stored.Tags)
	}

	// Every tag comes back with its name and value intact. Order is asserted
	// by name rather than by position: it is NOT insertion order.
	//
	// An earlier version of this test compared positionally and passed — but
	// only on a freshly created instance. On an instance that had already
	// seen an sp-source tag, the same page returned sp-source *last*, so
	// BookStack is ordering by something tied to instance history (tag-name
	// reuse) rather than by the order the tags were sent. Asserting position
	// here would make the suite fail depending on how much the dev or CI
	// instance had been used before it ran.
	//
	// shelfpress must therefore never depend on tag order, which is why
	// Tags.Get looks a tag up by name.
	for _, want := range sent {
		got, ok := stored.Tags.Get(want.Name)
		if !ok {
			t.Errorf("tag %q is missing from %v", want.Name, stored.Tags)
			continue
		}
		if got != want.Value {
			t.Errorf("tag %q = %q, want %q", want.Name, got, want.Value)
		}
	}
}

// TestTagOrderFieldIsIgnored pins that the `order` field is not honoured on
// input: everything comes back 0, and sequence is insertion order instead.
//
// shelfpress must therefore never encode meaning in tag order.
func TestTagOrderFieldIsIgnored(t *testing.T) {
	client := newClient(t)
	bookID := scratchBook(t, client)

	stored := storePage(t, client, bookstack.PageInput{
		BookID:   bookID,
		Name:     "tag order " + uniqueSuffix(t),
		Markdown: "body\n",
		Tags: bookstack.Tags{
			{Name: "b-second", Value: "1", Order: 5},
			{Name: "a-first", Value: "2", Order: 1},
		},
	})

	for _, tag := range stored.Tags {
		if tag.Order != 0 {
			t.Errorf("tag %q order = %d, want 0 (BookStack ignores the field on input)", tag.Name, tag.Order)
		}
	}
	// Deliberately no positional assertion: BookStack's tag order is not
	// insertion order and varies with instance history (see
	// TestTagRoundTrip). What matters is that the explicit `order` field was
	// ignored, asserted above.
}

// TestTagValueTruncatedAt191 pins the silent truncation that threatens
// identity.
//
// A tag value longer than 191 characters is stored truncated, with no error.
// Because sp-source holds a repo-relative path, two files whose paths agree
// in their first 191 characters collide onto one identity — see
// TestLongPathsCollideOnIdentity.
func TestTagValueTruncatedAt191(t *testing.T) {
	client := newClient(t)
	bookID := scratchBook(t, client)

	tests := []struct {
		name    string
		length  int
		wantLen int
	}{
		{"at the limit", maxFieldLen, maxFieldLen},
		{"one over", maxFieldLen + 1, maxFieldLen},
		{"far over", 400, maxFieldLen},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value := strings.Repeat("V", tt.length)
			stored := storePage(t, client, bookstack.PageInput{
				BookID:   bookID,
				Name:     "tag len " + uniqueSuffix(t),
				Markdown: "body\n",
				Tags:     bookstack.Tags{{Name: "long", Value: value}},
			})

			if len(stored.Tags) != 1 {
				t.Fatalf("got %d tags, want 1", len(stored.Tags))
			}
			if got := len(stored.Tags[0].Value); got != tt.wantLen {
				t.Errorf("sent a %d-character value, stored length %d, want %d", tt.length, got, tt.wantLen)
			}
		})
	}
}

// TestLongPathsShareATruncatedTagValue pins BookStack's truncation at the tag
// level: two paths differing only after character 191 store the *same*
// sp-source value.
//
// This is BookStack's behaviour, not a shelfpress bug, and it has not changed.
// What changed is shelfpress's response to it (#39): the planner now compares
// identity in the stored form, so a long path is matched rather than being
// re-created and simultaneously reported as orphaned. When two paths genuinely
// collide here, a sync refuses with ErrIdentityCollision instead of guessing —
// covered by TestIdentityCollisionIsRefused in internal/sync.
func TestLongPathsShareATruncatedTagValue(t *testing.T) {
	client := newClient(t)
	bookID := scratchBook(t, client)

	// Identical for the first 191 characters, differing only after the
	// truncation point.
	shared := "docs/" + strings.Repeat("x", maxFieldLen-len("docs/"))
	alpha, bravo := shared+"/alpha.md", shared+"/bravo.md"

	if len(alpha) <= maxFieldLen || len(bravo) <= maxFieldLen {
		t.Fatalf("test paths must exceed %d characters, got %d and %d", maxFieldLen, len(alpha), len(bravo))
	}

	var storedValues []string
	for _, source := range []string{alpha, bravo} {
		stored := storePage(t, client, bookstack.PageInput{
			BookID:   bookID,
			Name:     "collide " + uniqueSuffix(t),
			Markdown: "body\n",
			Tags:     bookstack.Tags{{Name: "sp-collide-probe", Value: source}},
		})
		if len(stored.Tags) != 1 {
			t.Fatalf("got %d tags, want 1", len(stored.Tags))
		}
		storedValues = append(storedValues, stored.Tags[0].Value)
	}

	if storedValues[0] != storedValues[1] {
		t.Fatalf("paths differing after character %d stored distinctly;\n"+
			"BookStack no longer truncates at %d, so the identity handling in internal/sync "+
			"rests on a finding that needs re-verifying:\n  %q\n  %q",
			maxFieldLen, maxFieldLen, storedValues[0], storedValues[1])
	}
}

// TestTitleRoundTrip pins title handling: trimmed at both ends, unicode
// preserved, and silently truncated at 191 characters.
func TestTitleRoundTrip(t *testing.T) {
	client := newClient(t)
	bookID := scratchBook(t, client)

	tests := []struct {
		name string
		send string
		want string
	}{
		{"leading spaces trimmed", "   spaced", "spaced"},
		{"trailing spaces trimmed", "spaced   ", "spaced"},
		{"inner tab preserved", "a\tb", "a\tb"},
		{"unicode preserved", "café åäö 中文", "café åäö 中文"},
		{"em dash preserved", "A — B", "A — B"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored := storePage(t, client, bookstack.PageInput{
				BookID:   bookID,
				Name:     tt.send,
				Markdown: "body\n",
			})
			if stored.Name != tt.want {
				t.Errorf("title round trip:\n sent %q\n  got %q\n want %q", tt.send, stored.Name, tt.want)
			}
		})
	}

	t.Run("truncated at 191 characters", func(t *testing.T) {
		stored := storePage(t, client, bookstack.PageInput{
			BookID:   bookID,
			Name:     strings.Repeat("T", maxFieldLen+10),
			Markdown: "body\n",
		})
		if got := len(stored.Name); got != maxFieldLen {
			t.Errorf("sent a %d-character title, stored length %d, want %d",
				maxFieldLen+10, got, maxFieldLen)
		}
	})

	t.Run("over 255 characters is rejected", func(t *testing.T) {
		_, err := client.CreatePage(testContext(t), bookstack.PageInput{
			BookID:   bookID,
			Name:     strings.Repeat("T", 256),
			Markdown: "body\n",
		})
		if err == nil {
			t.Fatal("a 256-character title succeeded, want a validation error")
		}

		var apiErr *bookstack.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode != 422 {
			t.Errorf("status = %d, want 422", apiErr.StatusCode)
		}
	})
}

// TestPriorityRoundTrip pins that priority is stored as sent and genuinely
// orders a book's contents — but only where BookStack sorts by it.
//
// The default /api/pages listing comes back in creation order and ignores
// priority entirely, so the NNNN filename prefix is not a way to read pages
// back in order. Ordering shows up in the book's own contents.
func TestPriorityRoundTrip(t *testing.T) {
	client := newClient(t)
	bookID := scratchBook(t, client)

	// Created in an order that disagrees with their priorities, so
	// "ordered correctly" cannot be creation order by accident.
	suffix := uniqueSuffix(t)
	created := []struct {
		name     string
		priority int
	}{
		{"zeta " + suffix, 1},
		{"alpha " + suffix, 3},
		{"mid " + suffix, 2},
	}

	for _, page := range created {
		stored := storePage(t, client, bookstack.PageInput{
			BookID:   bookID,
			Name:     page.name,
			Markdown: "body\n",
			Priority: page.priority,
		})
		if stored.Priority != page.priority {
			t.Errorf("page %q priority = %d, want %d", page.name, stored.Priority, page.priority)
		}
	}

	t.Run("the default page listing is not priority-ordered", func(t *testing.T) {
		// Priority round-trips exactly (asserted above), but the default
		// /api/pages listing returns creation order and ignores it. The
		// pages were created zeta(1), alpha(3), mid(2), so a listing in
		// priority order would have to be zeta, mid, alpha.
		//
		// Where priority *is* honoured is GET /api/books/{id}'s `contents`
		// array — verified by hand against 26.09.3 and recorded in
		// ARCHITECTURE.md. The client has no GetBook, and this issue is not
		// the place to add one, so that half of the finding is documented
		// rather than pinned here.
		pages, err := client.ListPages(testContext(t),
			bookstack.Filter{"filter[book_id]": strconv.Itoa(bookID)})
		if err != nil {
			t.Fatalf("listing pages: %v", err)
		}
		if len(pages) != len(created) {
			t.Fatalf("got %d pages, want %d", len(pages), len(created))
		}

		var got []string
		for _, page := range pages {
			got = append(got, page.Name)
		}
		creationOrder := []string{"zeta " + suffix, "alpha " + suffix, "mid " + suffix}

		for i := range creationOrder {
			if got[i] != creationOrder[i] {
				t.Errorf("page listing = %v, want creation order %v\n"+
					"If this now matches priority order, BookStack changed and the finding needs re-verifying.",
					got, creationOrder)
				break
			}
		}
	})
}

// TestLongTitleSyncIsIdempotent is the live regression for #38.
//
// BookStack truncates a stored page title at 191 characters. The planner used
// to compare the document's full title against the truncated one, so they never
// matched and "title changed" was emitted on every run — a rule 5 violation,
// and the same shape as #22: comparing against a value the API quietly
// rewrote. Titles are now compared in the form BookStack stores.
//
// BookStack's truncation itself has not changed, and is still pinned by
// TestTitleRoundTrip.
func TestLongTitleSyncIsIdempotent(t *testing.T) {
	client := newClient(t)

	// 192-255 characters: past the truncation point but inside the 255
	// validation limit, which is the band where BookStack silently truncates
	// instead of rejecting with a 422.
	longTitle := strings.Repeat("Decision ", 24) + "End" // 219 characters
	if n := len([]rune(longTitle)); n <= maxFieldLen || n >= 256 {
		t.Fatalf("fixture title must be between %d and 255 characters, got %d", maxFieldLen+1, n)
	}

	root := fixture(t, map[string]string{
		"0001-long-title.md": "# " + longTitle + "\n\nBody.\n",
	})

	cfg := testConfig(t, root)
	cleanupShelf(t, client, cfg)

	if first := syncDocs(t, client, cfg); first.IsEmpty() {
		t.Fatal("first sync planned nothing, want a page created")
	}

	second := planDocs(t, client, cfg)
	if !second.IsEmpty() {
		t.Errorf("second sync is not idempotent: %s", describeOps(second))
	}
}

// TestLongPathSyncIsIdempotent is the live regression for #39.
//
// A document whose repo-relative path exceeds BookStack's 191-character tag
// limit used to be re-created on every run *and* reported as orphaned at the
// same time: the planner keyed state on the truncated value BookStack stored
// but looked the document up by its full path. With pruning (v0.3) that would
// have deleted a page whose source file was still present.
func TestLongPathSyncIsIdempotent(t *testing.T) {
	client := newClient(t)

	// A path past the limit, in a directory tree the scanner will walk.
	deep := "docs/" + strings.Repeat("nested-directory/", 12) + "0001-decision.md"
	if len(deep) <= maxFieldLen {
		t.Fatalf("fixture path must exceed %d characters, got %d", maxFieldLen, len(deep))
	}

	root := fixture(t, map[string]string{
		deep: "# Deep Decision\n\nWe will keep the path long.\n",
	})

	cfg := testConfig(t, root)
	cleanupShelf(t, client, cfg)

	if first := syncDocs(t, client, cfg); first.IsEmpty() {
		t.Fatal("first sync planned nothing, want a page created")
	}

	second := planDocs(t, client, cfg)
	if !second.IsEmpty() {
		t.Errorf("second sync is not idempotent: %s", describeOps(second))
	}
	if len(second.Unmanaged) != 0 {
		t.Errorf("page reported as orphaned though its file is present: %+v\n"+
			"Pruning would delete the page for a file that still exists.", second.Unmanaged)
	}
}
