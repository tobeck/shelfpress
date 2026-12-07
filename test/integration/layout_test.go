//go:build integration

package integration

import (
	"sort"
	"strings"
	"testing"

	"github.com/tobeck/shelfpress/internal/bookstack"
	"github.com/tobeck/shelfpress/internal/config"
)

// TestMixedLayoutPublishesCorrectly is the live test for #43: a repository
// with subdirectories, a loose root file, and nesting deeper than one level
// publishes the structure docs/ARCHITECTURE.md describes.
//
// Asserted against the API rather than against the plan: the plan is what
// shelfpress intended, and the point of this suite is what BookStack actually
// holds.
func TestMixedLayoutPublishesCorrectly(t *testing.T) {
	client := newClient(t)

	root := fixture(t, map[string]string{
		// Subdirectory -> book, two pages.
		"backend/0001-use-quarkus.md": "# Use Quarkus\n\nQuarkus for the backend.\n",
		"backend/0002-use-kafka.md":   "# Use Kafka\n\nKafka between services.\n",

		// Another subdirectory -> its own book.
		"web-ui/0001-use-vuejs.md": "# Use VueJS\n\nVueJS for the UI.\n",

		// Nesting deeper than one level flattens into the top-level book.
		"backend/storage/0003-use-postgres.md": "# Use Postgres\n\nPostgres for storage.\n",

		// Loose root file -> its own book holding one page.
		"0001-record-decisions.md": "# Record Decisions\n\nWe will record them.\n",
	})

	cfg := testConfig(t, root)
	cleanupShelf(t, client, cfg)

	if first := syncDocs(t, client, cfg); first.IsEmpty() {
		t.Fatal("first sync planned nothing")
	}

	t.Run("one book per subdirectory plus one per loose file", func(t *testing.T) {
		shelf := findShelf(t, client, cfg.Shelf)

		var got []string
		for _, book := range shelf.Books {
			got = append(got, book.Name)
		}
		sort.Strings(got)

		want := []string{"Backend", "Record Decisions", "Web Ui"}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("shelf holds books %v, want %v", got, want)
		}
	})

	t.Run("pages land in the book their directory maps to", func(t *testing.T) {
		books := booksByName(t, client, cfg)

		tests := []struct {
			source string
			book   string
		}{
			{"backend/0001-use-quarkus.md", "Backend"},
			{"backend/0002-use-kafka.md", "Backend"},
			{"backend/storage/0003-use-postgres.md", "Backend"},
			{"web-ui/0001-use-vuejs.md", "Web Ui"},
			{"0001-record-decisions.md", "Record Decisions"},
		}

		for _, tt := range tests {
			t.Run(tt.source, func(t *testing.T) {
				page := findPage(t, client, cfg, tt.source)
				wantID, ok := books[tt.book]
				if !ok {
					t.Fatalf("book %q does not exist; books are %v", tt.book, books)
				}
				if page.BookID != wantID {
					t.Errorf("page is in book %d, want %q (%d)", page.BookID, tt.book, wantID)
				}
				requireTag(t, page.Tags, "sp-source", tt.source)
			})
		}
	})

	t.Run("the deep file keeps its full path in sp-source", func(t *testing.T) {
		// Flattening changes which book a page lands in, never its identity.
		page := findPage(t, client, cfg, "backend/storage/0003-use-postgres.md")
		if page.Name != "Use Postgres" {
			t.Errorf("title = %q, want %q", page.Name, "Use Postgres")
		}
	})

	t.Run("a second sync changes nothing", func(t *testing.T) {
		// Rule 5 across several books: no repeated book creation and no
		// shelf-membership rewrite.
		second := planDocs(t, client, cfg)
		if !second.IsEmpty() {
			t.Errorf("second sync is not idempotent: %s", describeOps(second))
		}
	})
}

// booksByName maps the shelf's book names to their IDs.
func booksByName(t *testing.T, client *bookstack.APIClient, cfg config.Config) map[string]int {
	t.Helper()

	shelf := findShelf(t, client, cfg.Shelf)
	books := make(map[string]int, len(shelf.Books))
	for _, book := range shelf.Books {
		books[book.Name] = book.ID
	}
	return books
}

// TestDeepTreeWithLongPaths covers the interaction #43 flagged: deeper trees
// make paths long, so the sp-source truncation handled in #39 becomes more
// reachable. A deep file must still publish once and stay idempotent.
func TestDeepTreeWithLongPaths(t *testing.T) {
	client := newClient(t)

	// Comfortably past BookStack's 191-character tag-value limit, reached the
	// way a real repository would: nesting, not one absurd filename.
	deep := "backend/" + strings.Repeat("deeply-nested-directory/", 8) + "0001-decision.md"
	if len(deep) <= 191 {
		t.Fatalf("fixture path must exceed 191 characters, got %d", len(deep))
	}

	root := fixture(t, map[string]string{
		deep:                "# Deep Decision\n\nStill one page.\n",
		"backend/0001-a.md": "# Shallow Decision\n\nSame book.\n",
	})

	cfg := testConfig(t, root)
	cleanupShelf(t, client, cfg)

	if first := syncDocs(t, client, cfg); first.IsEmpty() {
		t.Fatal("first sync planned nothing")
	}

	t.Run("both files share the top-level book", func(t *testing.T) {
		books := booksByName(t, client, cfg)
		if _, ok := books["Backend"]; !ok {
			t.Fatalf("book \"Backend\" does not exist; books are %v", books)
		}
		if len(books) != 1 {
			t.Errorf("got books %v, want only \"Backend\" — nesting must flatten", books)
		}
	})

	t.Run("a second sync changes nothing and reports no orphan", func(t *testing.T) {
		// The #39 regression, now reachable through ordinary directory
		// nesting: a truncated sp-source must still match its file, or the
		// page is re-created and simultaneously looks deleted.
		second := planDocs(t, client, cfg)
		if !second.IsEmpty() {
			t.Errorf("second sync is not idempotent: %s", describeOps(second))
		}
		if len(second.Unmanaged) != 0 {
			t.Errorf("page reported as orphaned though its file is present: %+v", second.Unmanaged)
		}
	})
}
