// Package scan walks a documentation directory and turns the markdown files
// it finds into documents the planner can diff against BookStack.
//
// It implements the three mapping rules in docs/ARCHITECTURE.md:
// a subdirectory becomes a book holding its markdown files, a loose file
// directly under the root becomes its own book holding one page, and a mixed
// tree applies both side by side. No layout is an error.
package scan

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tobeck/shelfpress/internal/document"
)

// markdownExt is the only file extension shelfpress publishes.
const markdownExt = ".md"

// Document is a markdown file found under the docs root, ready to publish.
type Document struct {
	// SourcePath identifies the file and is written to BookStack as the
	// sp-source tag. It is always slash-separated so a sync from Windows
	// matches one from Linux, and it is the identity key for the whole
	// reconcile — see docs/ARCHITECTURE.md.
	SourcePath string

	// BookName is the book this document belongs to: the containing
	// subdirectory's name for a file in one, and the document's own title for
	// a loose file directly under the root.
	//
	// It lives on Document rather than in a parallel map so the planner
	// cannot pair a document with the wrong book.
	BookName string

	// Title, Body, Priority and Frontmatter come from parsing the file.
	Title       string
	Body        string
	Priority    int
	Frontmatter map[string]any
}

// Options controls a walk.
type Options struct {
	// Root is the directory to scan.
	Root string

	// Base is the directory SourcePath is reported relative to, normally the
	// repository root. When empty, paths are relative to Root.
	Base string

	// Warnf receives non-fatal notices, such as a skipped irregular file.
	// When nil, notices are discarded.
	Warnf func(format string, args ...any)
}

// Walk returns a Document for every markdown file under the root, sorted by
// SourcePath so that plans are stable between runs.
//
// Each document carries the book it belongs to, per the mapping rules in
// docs/ARCHITECTURE.md: a file in a subdirectory joins that subdirectory's
// book; a loose file directly under the root becomes its own book holding one
// page. An empty directory, and a directory holding no markdown, are not
// errors and produce no book.
func Walk(opts Options) ([]Document, error) {
	if opts.Root == "" {
		return nil, fmt.Errorf("scan: root directory is required")
	}

	entries, err := os.ReadDir(opts.Root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("scan: docs root %q does not exist", opts.Root)
		}
		return nil, fmt.Errorf("scan: reading docs root %q: %w", opts.Root, err)
	}

	base := opts.Base
	if base == "" {
		base = opts.Root
	}

	docs := make([]Document, 0, len(entries))

	// bookDirs maps a derived book name back to the first directory that
	// produced it, so a collision can name both sides.
	bookDirs := make(map[string]string, len(entries))

	for _, entry := range entries {
		name := entry.Name()

		// Dotfiles and dot-directories are editor and VCS noise, never
		// content.
		if strings.HasPrefix(name, ".") {
			continue
		}

		path := filepath.Join(opts.Root, name)

		if entry.IsDir() {
			// Subdirectory -> book. Files at any depth below it join that
			// same book: nesting deeper than one level is flattened, with the
			// full relative path kept in SourcePath. Chapters are the natural
			// home for real nesting and stay unused before v1.0.
			bookName := document.TitleFromDirName(name)

			// Two directory names can humanise to the same book name
			// ("web-ui" and "web_ui" both give "Web Ui"), which merges their
			// pages into one book. Nothing is lost — identity is sp-source,
			// not the book — but it is surprising, so say so rather than
			// letting it happen quietly. A warning never blocks a publish.
			if first, clash := bookDirs[bookName]; clash {
				warn(opts, "directories %q and %q both map to book %q, so their pages share one book",
					first, name, bookName)
			} else {
				bookDirs[bookName] = name
			}

			found, err := walkBookDir(opts, base, path, bookName)
			if err != nil {
				return nil, err
			}
			docs = append(docs, found...)
			continue
		}

		doc, ok, err := consider(opts, base, path)
		if err != nil {
			return nil, err
		}
		if ok {
			// Loose root file -> its own book holding one page. The book takes
			// the document's title, so it matches the page inside it.
			doc.BookName = doc.Title
			docs = append(docs, doc)
		}
	}

	slices.SortFunc(docs, func(a, b Document) int {
		return strings.Compare(a.SourcePath, b.SourcePath)
	})
	return docs, nil
}

// walkBookDir collects every markdown file at or below dir into one book.
func walkBookDir(opts Options, base, dir, bookName string) ([]Document, error) {
	var docs []Document

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("scan: walking %s: %w", path, err)
		}
		if strings.HasPrefix(entry.Name(), ".") {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}

		doc, ok, err := consider(opts, base, path)
		if err != nil {
			return err
		}
		if ok {
			doc.BookName = bookName
			docs = append(docs, doc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return docs, nil
}

// consider decides whether one file becomes a Document, reporting false for
// files that are skipped. BookName is left to the caller, which knows whether
// the file sits in a subdirectory or loose under the root.
func consider(opts Options, base, full string) (Document, bool, error) {
	name := filepath.Base(full)

	if !strings.EqualFold(filepath.Ext(name), markdownExt) {
		return Document{}, false, nil
	}

	// A symlink reported by the walk is not followed blindly: resolve it and
	// skip anything that is not a regular file.
	info, err := os.Stat(full)
	if err != nil {
		return Document{}, false, fmt.Errorf("scan: reading %s: %w", full, err)
	}
	if !info.Mode().IsRegular() {
		warn(opts, "skipping %q: not a regular file", name)
		return Document{}, false, nil
	}

	content, err := os.ReadFile(full) //nolint:gosec // path is built from the configured root
	if err != nil {
		return Document{}, false, fmt.Errorf("scan: reading %s: %w", full, err)
	}

	sourcePath, err := relativeTo(base, full)
	if err != nil {
		return Document{}, false, err
	}

	parsed, err := document.Parse(sourcePath, content)
	if err != nil {
		return Document{}, false, fmt.Errorf("scan: %w", err)
	}

	return Document{
		SourcePath:  sourcePath,
		Title:       parsed.Title,
		Body:        parsed.Body,
		Priority:    parsed.Priority,
		Frontmatter: parsed.Frontmatter,
	}, true, nil
}

// relativeTo expresses path relative to base using forward slashes, so the
// same file yields the same SourcePath on every operating system.
func relativeTo(base, path string) (string, error) {
	absBase, err := filepath.Abs(base)
	if err != nil {
		return "", fmt.Errorf("scan: resolving %q: %w", base, err)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("scan: resolving %q: %w", path, err)
	}

	rel, err := filepath.Rel(absBase, absPath)
	if err != nil {
		return "", fmt.Errorf("scan: relating %q to %q: %w", path, base, err)
	}
	return filepath.ToSlash(rel), nil
}

// warn reports a non-fatal notice when the caller supplied a sink.
func warn(opts Options, format string, args ...any) {
	if opts.Warnf != nil {
		opts.Warnf(format, args...)
	}
}
