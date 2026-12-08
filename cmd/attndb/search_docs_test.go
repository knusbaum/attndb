package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjn/attndb/internal/chunk"
	"github.com/kjn/attndb/internal/db"
	"github.com/kjn/attndb/internal/encode"
	"github.com/kjn/attndb/internal/pass"
	"github.com/kjn/attndb/internal/store"
)

// TestSearchDocsTool runs the search_docs handler over a real (stub-encoded,
// in-memory) index of a temp vault: one entry per document, with file
// metadata, match counts, headings and snippets read from disk.
func TestSearchDocsTool(t *testing.T) {
	svc := testVault(t)
	files := map[string]string{
		"retries.md": "# Retries\n\n## Backoff\n\nClients retry with exponential backoff.\n\n" +
			"## Jitter\n\nRetry backoff adds jitter so clients retry apart.\n\n" +
			"## Limits\n\nRetry backoff gives up after five retry attempts.\n",
		"cache.md": "# Cache\n\nResponses are cached for sixty seconds. A retry may hit the cache.\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(svc.root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	docs, err := loadDocs(svc.root)
	if err != nil {
		t.Fatal(err)
	}
	single, multi := encode.NewStubSingle(64), encode.NewStubMulti(64)
	svc.db = db.New([]pass.Pass{
		pass.NewPerTokenPass("tok-section", chunk.BySection(200, 32), multi, store.NewMemory("tok")),
		pass.NewSingleVectorPass("para", chunk.ByParagraph(), single, store.NewMemory("para")),
		pass.NewSingleVectorPass("doc", chunk.WholeDoc(), single, store.NewMemory("doc"), pass.WithWeight(0.25)),
	})
	if err := svc.db.Ingest(context.Background(), docs); err != nil {
		t.Fatal(err)
	}

	_, out, err := svc.searchDocs(context.Background(), nil, searchDocsInput{Query: "retry backoff", K: 5})
	if err != nil {
		t.Fatalf("search_docs: %v", err)
	}
	seen := map[string]bool{}
	for _, d := range out.Docs {
		if seen[d.Path] {
			t.Fatalf("document %s listed twice", d.Path)
		}
		seen[d.Path] = true
	}
	if len(out.Docs) == 0 || out.Docs[0].Path != "/retries.md" {
		t.Fatalf("want /retries.md first, got %+v", out.Docs)
	}
	top := out.Docs[0]
	if top.Modified == "" {
		t.Error("modified time missing")
	}
	if len(top.Top) < 1 || len(top.Top) > searchDocsTop {
		t.Errorf("matches = %d, top = %d entries", top.Matches, len(top.Top))
	}
	sum := 0
	for _, c := range top.PassHits {
		sum += c
	}
	if top.Matches != sum {
		t.Errorf("matches = %d, want the sum of pass_hits %d", top.Matches, sum)
	}
	if top.Score != top.Top[0].Score {
		t.Errorf("doc score %v != best match score %v", top.Score, top.Top[0].Score)
	}
	for _, m := range top.Top {
		if !strings.HasPrefix(m.Heading, "Retries") || m.StartLine < 1 || m.Snippet == "" {
			t.Errorf("bad match: %+v", m)
		}
	}
	if len(top.PassHits) == 0 {
		t.Error("pass hits missing")
	}

	// A gate above every score yields no documents.
	_, gated, err := svc.searchDocs(context.Background(), nil, searchDocsInput{Query: "retry backoff", Min: 1e9})
	if err != nil {
		t.Fatal(err)
	}
	if len(gated.Docs) != 0 {
		t.Fatalf("gate 1e9: want no docs, got %d", len(gated.Docs))
	}
}
