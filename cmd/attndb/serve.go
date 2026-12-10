package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	_ "net/http/pprof" // registers /debug/pprof handlers on DefaultServeMux (served only when -debug-addr is set)
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kjn/attndb/internal/chunk"
	"github.com/kjn/attndb/internal/core"
	"github.com/kjn/attndb/internal/corpus"
	"github.com/kjn/attndb/internal/db"
	"github.com/kjn/attndb/internal/mcpauth"
	"github.com/kjn/attndb/internal/reconcile"
	"github.com/kjn/attndb/internal/watch"
)

// runServe starts the always-on daemon: it builds the DB once (resident
// encoders), keeps the index in sync with the docs directory via a file
// watcher + reconciler, recalibrates lazily as the corpus drifts, and serves
// search over MCP (Streamable HTTP).
func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	c := registerCommon(fs)
	authConfig := mcpauth.Flags(fs)
	addr := fs.String("addr", "localhost:8765", "HTTP listen address for the MCP server")
	poll := fs.Duration("poll", 30*time.Second, "poll interval for the fallback watcher (no native FSEvents)")
	resync := fs.Duration("resync", 5*time.Minute, "periodic full ReconcileAll backstop (catches bulk/dir ops the granular watcher misses)")
	idle := fs.Duration("recal-idle", 2*time.Minute, "after edits settle, recalibrate if at least -recal-floor docs changed")
	floor := fs.Int("recal-floor", 5, "minimum changed docs before the idle debounce recalibrates (small edits ride the staleness cap)")
	maxStale := fs.Duration("recal-max-stale", time.Hour, "recalibrate at most this often when any change is pending (staleness cap)")
	defMin := fs.Float64("min", 0, "default relevance gate for search_docs and search_passages (0 = no gate)")
	debugAddr := fs.String("debug-addr", "", "if set, serve net/http/pprof + debug on this address (e.g. localhost:6060)")
	memlog := fs.Duration("memlog", 5*time.Minute, "interval to log Go memstats + process RSS (0 disables); the rss-minus-Go-heap gap is native/ONNX memory")
	fs.Parse(args)

	auth, err := mcpauth.New(*authConfig)
	if err != nil {
		return fmt.Errorf("MCP auth: %w", err)
	}
	defer auth.Close()

	if *c.store != "qdrant" {
		return fmt.Errorf("serve requires -store qdrant (the index must persist across restarts)")
	}
	// Canonicalize the root: the OS watcher (FSEvents on macOS) reports
	// symlink-resolved absolute paths (e.g. /private/var/… for /var/…), so the
	// reconciler's root must match or filepath.Rel yields bogus ../.. doc IDs
	// and updates/deletes fail to line up with the startup-indexed IDs.
	root := *c.docs
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	// Confined handle for the filesystem tools: os.Root guarantees no operation
	// escapes the vault via "..", an absolute path, or a symlink pointing out
	// (it returns an error instead), and is safe for concurrent use.
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("open vault root: %w", err)
	}
	defer rootFS.Close()
	ctx := context.Background()

	// Share the pools and ColBERT encoder between search and ingest. CPU and
	// CoreML ingest use an ephemeral pooled session to bound memory across
	// passes. See docs/proposal-onnx-memory.md.
	mk, err := poolFactory(*c.store, *c.qaddr)
	if err != nil {
		return err
	}
	multi, querySingle, err := encoders(*c.encoder, *c.dim, *c.model, *c.provider)
	if err != nil {
		return err
	}
	pools, err := newPools(*c.encoder, *c.ns, mk)
	if err != nil {
		return err
	}
	t := tuning{recallK: *c.recallK, epsilon: *c.epsilon, peak: *c.peak, wTok: *c.wTok, wPara: *c.wPara, wDoc: *c.wDoc}
	database := assembleDB(multi, querySingle, pools, t)

	if calib, err := loadCalibration(*c.calib, *c.encoder); err != nil {
		return err
	} else if calib != nil {
		database.SetCalibration(calib)
	}

	var newIngester func() (reconcile.Ingester, error)
	// MIGraphX keeps both compiled sessions alive across queries and reconciles.
	if *c.provider != "migraphx" {
		newIngester = func() (reconcile.Ingester, error) {
			single, closeSingle, err := singleEncoder(*c.encoder, *c.dim, *c.model, *c.provider)
			if err != nil {
				return nil, err
			}
			return &ingestDB{db: assembleDB(multi, single, pools, t), closeSingle: closeSingle}, nil
		}
	}

	rec := reconcile.New(root, database, newIngester)
	log.Printf("startup reconcile of %s …", root)
	changed, err := rec.ReconcileAll(ctx)
	if err != nil {
		return fmt.Errorf("startup reconcile: %w", err)
	}
	log.Printf("startup reconcile: %d document(s) changed, %d indexed", changed, rec.Count())

	svc := &vaultService{
		db:        database,
		rec:       rec,
		root:      root,
		rootFS:    rootFS,
		calibPath: *c.calib,
		encoder:   *c.encoder,
		defMin:    *defMin,
		idle:      *idle,
		idleFloor: *floor,
		recalSem:  make(chan struct{}, 1),
		reads:     newReadState(),
	}
	if changed > 0 {
		svc.recalibrate(ctx) // fresh corpus → get calibration in line before serving
	}

	w, err := watch.Best(root, *poll)
	if err != nil {
		return fmt.Errorf("watcher: %w", err)
	}
	defer w.Close()
	go svc.watchLoop(ctx, w, *resync, *maxStale)

	// Diagnostics. The daemon's memory footprint is dominated by native ONNX
	// Runtime allocations (not the Go heap), so watch process RSS against Go's
	// own memstats: a growing rss-minus-Go-heap gap is native/ORT growth. pprof
	// (opt-in via -debug-addr) covers the Go side if that ever climbs instead.
	if *memlog > 0 {
		go memLogLoop(ctx, *memlog)
	}
	if *debugAddr != "" {
		go func() {
			log.Printf("debug/pprof server on http://%s/debug/pprof/", *debugAddr)
			if err := http.ListenAndServe(*debugAddr, nil); err != nil {
				log.Printf("debug server: %v", err)
			}
		}()
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "attndb", Version: "0.1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name: "search_docs",
		Description: "Search the user's indexed document vault (their personal notes / knowledge corpus). " +
			"This is the default search: reach for it before answering any question the user's own notes " +
			"might cover — prefer a search over guessing about their specific material. Returns one result " +
			"per document, ranked by its best match, so one long note can't crowd out the others. Phrase " +
			"queries as natural language with specific, entity-rich terms (names, error codes, distinctive " +
			"nouns); it matches meaning, not exact keywords. Each document comes with its best-match score, " +
			"last-modified time, how many of its spans matched broken down by retrieval pass (tok-section = " +
			"token-level, para = paragraph, doc = whole document), and up to per_doc (default 3) best matches " +
			"with line range, section heading and snippet. A document matched only by the whole-document pass " +
			"is topically related but has no specific passage, so it lists no matches. Scores are calibrated: " +
			"a low top score means no confident match — say you found nothing relevant rather than dressing " +
			"up a weak hit. Ranking is by relevance, not date: for \"latest\" or \"recent\" questions, compare " +
			"the modified times or use list_docs. Use a small k (3–5) for focused questions, larger when " +
			"surveying. To read more, call read_doc with the path and a match's start line; to collect many " +
			"passages regardless of which document they are in, use search_passages. Always cite the path and " +
			"line so the user can verify.",
	}, svc.searchDocs)
	mcp.AddTool(server, &mcp.Tool{
		Name: "search_passages",
		Description: "Find the best-matching individual passages in the user's vault, ranked across all " +
			"documents, with no limit on how many come from one document. A specialized tool: use it when " +
			"you need passages rather than documents — e.g. every place a long note discusses X, or several " +
			"facts from one investigation. For general vault search (what the user has on a topic, prior " +
			"research, decisions), use search_docs instead: here a single long document can fill every slot " +
			"and hide the others. Phrase queries as natural language with specific, entity-rich terms; it " +
			"matches meaning, not exact keywords. Returns matches best-first, each with a document path, the " +
			"line range of the match, a calibrated score (same scale as search_docs), and a snippet. A low " +
			"top score means no confident match. To read more around a match, call read_doc with the path " +
			"and start line. Always cite the path and line so the user can verify.",
	}, svc.searchPassages)
	mcp.AddTool(server, &mcp.Tool{
		Name: "list_docs",
		Description: "List documents in the user's vault, optionally filtered by a glob `pattern` matched " +
			"against the absolute vault path — e.g. `/daily/*.md` (one directory), `/Research/**/*.md` " +
			"(any depth), or `/daily/2026-07-*.md`. `*` matches any run of characters except `/`, `**` also " +
			"crosses `/`, `?` matches one character; omit `pattern` to list every document. Results are " +
			"sorted most-recently-modified first. Use this to browse what exists, to check whether a document " +
			"is already there before creating it (e.g. today's log), or to find a path when you don't have " +
			"one from a search. This is a directory listing, not a content search — for that, use " +
			"search_docs.",
	}, svc.listDocs)
	mcp.AddTool(server, &mcp.Tool{
		Name: "read_doc",
		Description: "Read a document from the user's vault by its absolute vault path. Returns the text " +
			"verbatim — exactly the bytes in the file, with no line-number prefixes — so what you read can be " +
			"passed straight back as edit_doc's `old_string`. The range you got is reported separately as " +
			"`start_line`/`end_line`/`total_lines`. Reads from line `offset` (default 1) for up to `limit` " +
			"lines (default 2000); page through a large document by advancing `offset` instead of pulling it " +
			"all into context. Pairs with search_docs and search_passages, which give you a path and start " +
			"line to read around. " +
			"Convention: read a document before editing it.",
	}, svc.readDoc)
	mcp.AddTool(server, &mcp.Tool{
		Name: "write_doc",
		Description: "Create or overwrite a markdown document in the user's vault at an absolute vault path, " +
			"creating parent folders as needed. Use it to save durable notes or research so they become " +
			"searchable later. Set `append` to add `content` to the end of the document instead of replacing " +
			"it (creating it if absent) — the right way to grow a running log or add a section, since it " +
			"needs no read-modify-write round trip. Overwriting a document that already exists requires " +
			"having read it with read_doc first, and the file must not have changed since; if it has, read it " +
			"again and redo the change against the current text. Creating a new document and appending are " +
			"not restricted. A written document becomes searchable shortly after, not instantly — to confirm " +
			"it landed, search again after a moment rather than expecting an immediate hit. To change part of " +
			"an existing document prefer edit_doc over rewriting the whole thing. Paths must be inside the " +
			"vault and end in .md.",
	}, svc.writeDoc)
	mcp.AddTool(server, &mcp.Tool{
		Name: "edit_doc",
		Description: "Edit a document in the user's vault by replacing an exact string. `old_string` must " +
			"match the file exactly and be unique, unless `replace_all` is set. read_doc returns text " +
			"verbatim, so text you read can be used as `old_string` as-is. Prefer this over rewriting a " +
			"whole document when you are updating part of it; to add to the end of a document, use write_doc " +
			"with `append`. Convention: read the document first. Paths must be inside the vault and end in .md.",
	}, svc.editDoc)
	mcp.AddTool(server, &mcp.Tool{
		Name: "delete_doc",
		Description: "Delete a document from the user's vault by its absolute vault path. It stops being " +
			"searchable shortly after removal. Paths must be inside the vault and end in .md.",
	}, svc.deleteDoc)

	handler := newMCPHTTPHandler(server, auth)
	log.Printf("attndb MCP server listening on http://%s (ns=%q, docs=%s)", *addr, *c.ns, root)
	if auth == nil {
		log.Printf("WARNING: MCP authentication is disabled; use loopback for local development only")
	}
	// No WriteTimeout: Streamable HTTP may hold SSE responses open.
	httpServer := &http.Server{Addr: *addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 32 << 10}
	return httpServer.ListenAndServe()
}

// newMCPHTTPHandler keeps the SDK's local DNS-rebinding/CSRF protection in
// unauthenticated mode. In authenticated mode the outer layer accepts only
// explicit bearer credentials, never ambient cookies: browser clients may be
// cross-origin and a loopback reverse proxy may preserve the public Host.
func newMCPHTTPHandler(server *mcp.Server, auth *mcpauth.Server) http.Handler {
	opts := &mcp.StreamableHTTPOptions{}
	if auth != nil {
		opts.DisableLocalhostProtection = true
		opts.CrossOriginProtection = &http.CrossOriginProtection{}
		opts.CrossOriginProtection.AddInsecureBypassPattern("/")
	}
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, opts)
	return auth.Handler(transport)
}

// vaultService bundles the resident DB, reconciler, and calibration policy that
// the watch loop and the MCP tools share.
type vaultService struct {
	db        *db.DB
	rec       *reconcile.Reconciler
	root      string   // canonical absolute path of the vault root on the host
	rootFS    *os.Root // confined handle: all tool filesystem ops go through it
	calibPath string
	encoder   string
	defMin    float64
	idle      time.Duration
	idleFloor int
	recalSem  chan struct{} // size-1: at most one background recalibration
	reads     *readState    // per-MCP-session read tracking (read-before-overwrite)
}

// ingestDB is a reconcile.Ingester backed by a DB whose single-vector session is
// ephemeral: Close destroys that session (freeing the large-encode working set)
// while the shared pools and ColBERT encoder live on.
type ingestDB struct {
	db          *db.DB
	closeSingle func() error
}

func (i *ingestDB) Ingest(ctx context.Context, docs []core.Document) error {
	return i.db.Ingest(ctx, docs)
}

func (i *ingestDB) Close() error { return i.closeSingle() }

// watchLoop applies watcher batches to the index and drives the recalibration
// policy: recalibrate when the corpus has drifted enough (churn ceiling) or has
// gone quiet for a while after changes (idle debounce).
func (s *vaultService) watchLoop(ctx context.Context, w watch.Watcher, resync, maxStale time.Duration) {
	dirty := 0
	idleTimer := time.NewTimer(s.idle)
	idleTimer.Stop()
	// Backstop: a periodic full ReconcileAll catches changes the granular
	// watcher can miss — chiefly bulk/directory operations (rm -rf a subdir, a
	// folder rename, a bulk sync), which FSEvents may report at directory
	// granularity that Reconcile(paths) skips. Diffing 100s of docs is seconds
	// and no-ops when nothing changed.
	backstop := time.NewTicker(resync)
	defer backstop.Stop()
	// Staleness cap: fold any lingering sub-floor changes into calibration at
	// most once per interval, so slow trickle edits never leave it stale.
	stale := time.NewTicker(maxStale)
	defer stale.Stop()

	recal := func() { s.recalibrate(ctx); dirty = 0 }

	apply := func(changed int, err error) {
		if err != nil {
			log.Printf("reconcile: %v", err)
			return
		}
		if changed == 0 {
			return
		}
		log.Printf("reconciled %d change(s)", changed)
		dirty += changed
		// Churn ceiling: enough of the corpus moved that calibration may have
		// meaningfully drifted — recalibrate now, regardless of the idle floor.
		if dirty >= max(20, s.rec.Count()/10) {
			recal()
			idleTimer.Stop()
		} else {
			idleTimer.Reset(s.idle) // otherwise wait for edits to settle
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case batch, ok := <-w.Events():
			if !ok {
				return
			}
			if len(batch) == 0 {
				apply(s.rec.ReconcileAll(ctx)) // poller / full resync request
			} else {
				apply(s.rec.Reconcile(ctx, batch)) // granular (FSEvents)
			}
		case <-backstop.C:
			apply(s.rec.ReconcileAll(ctx))
		case <-idleTimer.C:
			// Edits settled: recalibrate only if enough changed to matter. A
			// smaller pending count waits for the staleness cap.
			if dirty >= s.idleFloor {
				recal()
			}
		case <-stale.C:
			if dirty > 0 {
				recal()
			}
		}
	}
}

// recalibrate resamples the corpus and swaps in a fresh calibration in the
// background. It reads only document text (not the index), so it is safe
// concurrent with search and reconcile. At most one runs at a time.
func (s *vaultService) recalibrate(ctx context.Context) {
	select {
	case s.recalSem <- struct{}{}:
	default:
		return // one already in flight; the next trigger will catch up
	}
	go func() {
		defer func() { <-s.recalSem }()
		docs, err := loadDocs(s.root)
		if err != nil {
			log.Printf("recalibrate load: %v", err)
			return
		}
		samples := sampleQueries(docs, sampleQueriesN)
		calib, err := s.db.Calibrate(ctx, samples, noiseQueries())
		if err != nil {
			log.Printf("recalibrate: %v", err)
			return
		}
		s.db.SetCalibration(calib)
		if err := saveCalibration(s.calibPath, s.encoder, calib); err != nil {
			log.Printf("recalibrate save: %v", err)
			return
		}
		log.Printf("recalibrated from %d sample queries -> %s", len(samples), s.calibPath)
	}()
}

// memLogLoop periodically logs Go runtime memory against process RSS. The Go GC
// does not manage native (cgo/ONNX Runtime) allocations, so Go's own memstats
// stay flat even as the process grows; the gap (RSS − Go Sys) is that native
// footprint, and a steadily growing gap is the signal for a native leak or
// arena retention. RSS is read via `ps` (no portable stdlib for it on darwin).
func memLogLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	pid := strconv.Itoa(os.Getpid())
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			goSysMiB := int64(m.Sys >> 20)
			rssMiB, native := int64(-1), int64(-1)
			if out, err := exec.Command("ps", "-o", "rss=", "-p", pid).Output(); err == nil {
				if kb, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err == nil {
					rssMiB = kb / 1024
					native = rssMiB - goSysMiB
				}
			}
			log.Printf("mem: rss=%dMiB native(rss-go.sys)=%dMiB go.sys=%dMiB go.heapAlloc=%dMiB go.heapSys=%dMiB numGC=%d goroutines=%d",
				rssMiB, native, goSysMiB, m.HeapAlloc>>20, m.HeapSys>>20, m.NumGC, runtime.NumGoroutine())
		}
	}
}

// --- search_passages tool ---

type passagesInput struct {
	Query string  `json:"query" jsonschema:"the natural-language search query"`
	K     int     `json:"k,omitempty" jsonschema:"maximum number of results (default 5)"`
	Min   float64 `json:"min,omitempty" jsonschema:"drop results scoring below this calibrated threshold; omit to use the server default"`
}

type passageHit struct {
	Path      string  `json:"path" jsonschema:"absolute vault path of the matching document"`
	StartLine int     `json:"start_line" jsonschema:"1-based first line of the matched span"`
	EndLine   int     `json:"end_line" jsonschema:"1-based last line of the matched span"`
	Score     float64 `json:"score" jsonschema:"calibrated relevance score"`
	Snippet   string  `json:"snippet" jsonschema:"text of the matched span"`
}

type passagesOutput struct {
	Hits []passageHit `json:"hits" jsonschema:"ranked matches, best first"`
}

func (s *vaultService) searchPassages(ctx context.Context, _ *mcp.CallToolRequest, in passagesInput) (*mcp.CallToolResult, passagesOutput, error) {
	k := in.K
	if k <= 0 {
		k = 5
	}
	min := in.Min
	if min == 0 {
		min = s.defMin
	}
	results, err := s.db.Search(ctx, core.Query{Text: in.Query}, k)
	if err != nil {
		return nil, passagesOutput{}, err
	}
	results = gate(results, min)

	hits := make([]passageHit, 0, len(results))
	var b strings.Builder
	for i, r := range results {
		sn, startLine, endLine := s.spanPreview(r.DocID, r.Span)
		apiPath := "/" + filepath.ToSlash(r.DocID)
		hits = append(hits, passageHit{
			Path: apiPath, StartLine: startLine, EndLine: endLine,
			Score: float64(r.Score), Snippet: sn,
		})
		fmt.Fprintf(&b, "%d. [%.3f] %s:%d\n   %s\n", i+1, r.Score, apiPath, startLine, sn)
	}
	text := b.String()
	if text == "" {
		text = "no confident match"
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, passagesOutput{Hits: hits}, nil
}

// --- search_docs tool ---

type searchDocsInput struct {
	Query  string  `json:"query" jsonschema:"the natural-language search query"`
	K      int     `json:"k,omitempty" jsonschema:"maximum number of documents (default 5)"`
	Min    float64 `json:"min,omitempty" jsonschema:"drop documents whose best match scores below this calibrated threshold; omit to use the server default"`
	PerDoc int     `json:"per_doc,omitempty" jsonschema:"maximum matches to show per document (default 3)"`
}

type docMatch struct {
	StartLine int     `json:"start_line" jsonschema:"1-based first line of the match"`
	EndLine   int     `json:"end_line" jsonschema:"1-based last line of the match"`
	Score     float64 `json:"score" jsonschema:"calibrated relevance score of this match"`
	Heading   string  `json:"heading,omitempty" jsonschema:"Markdown heading path of the section the match is in, outermost first, joined by ' > '"`
	Snippet   string  `json:"snippet" jsonschema:"text of the match"`
}

type docHit struct {
	Path     string         `json:"path" jsonschema:"absolute vault path of the document"`
	Modified string         `json:"modified,omitempty" jsonschema:"last modified time, RFC3339"`
	Score    float64        `json:"score" jsonschema:"the document's best match score (calibrated)"`
	Matches  int            `json:"matches" jsonschema:"number of spans in this document that contributed to its score (the sum of pass_hits)"`
	PassHits map[string]int `json:"pass_hits" jsonschema:"per retrieval pass (tok-section = token-level within sections, para = paragraph, doc = whole document), how many of the document's spans contributed"`
	Top      []docMatch     `json:"top" jsonschema:"the best located matches in this document, best first (at most per_doc); empty when only the whole-document pass matched"`
}

type searchDocsOutput struct {
	Docs []docHit `json:"docs" jsonschema:"one entry per matching document, ranked by best match"`
}

// searchDocsPerDoc is how many matches search_docs shows per document by
// default.
const searchDocsPerDoc = 3

func (s *vaultService) searchDocs(ctx context.Context, _ *mcp.CallToolRequest, in searchDocsInput) (*mcp.CallToolResult, searchDocsOutput, error) {
	k := in.K
	if k <= 0 {
		k = 5
	}
	min := in.Min
	if min == 0 {
		min = s.defMin
	}
	perDoc := in.PerDoc
	if perDoc <= 0 {
		perDoc = searchDocsPerDoc
	}
	results, err := s.db.SearchDocs(ctx, core.Query{Text: in.Query}, k)
	if err != nil {
		return nil, searchDocsOutput{}, err
	}

	hits := make([]docHit, 0, len(results))
	var b strings.Builder
	for _, r := range results {
		if min > 0 && float64(r.Score) < min {
			break // ranked by best match: everything after is below the gate too
		}
		h := docHit{
			Path:     "/" + filepath.ToSlash(r.DocID),
			Score:    float64(r.Score),
			PassHits: r.PassHits,
		}
		if info, err := s.rootFS.Stat(r.DocID); err == nil {
			h.Modified = info.ModTime().UTC().Format(time.RFC3339)
		}
		raw, err := s.rootFS.ReadFile(r.DocID)
		text := ""
		if err == nil {
			text = string(raw)
		}
		for _, c := range r.PassHits {
			h.Matches += c
		}
		for _, pk := range r.Peaks {
			if len(h.Top) == perDoc {
				break
			}
			if !locatedMatch(pk) {
				continue // whole-document prior, not a passage
			}
			sn, startLine, endLine := previewIn(text, pk.Span)
			h.Top = append(h.Top, docMatch{
				StartLine: startLine, EndLine: endLine, Score: float64(pk.Score),
				Heading: strings.Join(chunk.HeadingPathAt(text, clampSpan(pk.Span, len(text)).Start), " > "),
				Snippet: sn,
			})
		}
		hits = append(hits, h)
		writeDocHit(&b, len(hits), h)
	}
	text := b.String()
	if text == "" {
		text = "no confident match"
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, searchDocsOutput{Docs: hits}, nil
}

// locatedMatch reports whether a peak has evidence from a pass that locates
// text (token-level or paragraph), not just the whole-document pass, whose
// flat deposit spans the entire file and would otherwise surface the start of
// the document as a "match".
func locatedMatch(pk db.DocPeak) bool {
	for _, p := range pk.Passes {
		if p != wholeDocPass {
			return true
		}
	}
	return false
}

// writeDocHit renders one search_docs result for the text content block.
func writeDocHit(b *strings.Builder, n int, h docHit) {
	passes := make([]string, 0, len(h.PassHits))
	for name, c := range h.PassHits {
		passes = append(passes, fmt.Sprintf("%s %d", name, c))
	}
	sort.Strings(passes)
	mod := h.Modified
	if mod == "" {
		mod = "unknown"
	}
	fmt.Fprintf(b, "%d. [%.3f] %s  (modified %s; %d matching spans: %s)\n",
		n, h.Score, h.Path, mod, h.Matches, strings.Join(passes, ", "))
	if len(h.Top) == 0 {
		fmt.Fprintf(b, "   (whole-document match only: related, no specific passage)\n")
	}
	for _, m := range h.Top {
		head := ""
		if m.Heading != "" {
			head = m.Heading + ": "
		}
		fmt.Fprintf(b, "   L%d-%d [%.3f] %s%s\n", m.StartLine, m.EndLine, m.Score, head, m.Snippet)
	}
}

// spanPreview reads the matched span fresh from disk and returns the snippet
// plus the 1-based line range it falls on. Reading current content (rather than
// storing it) keeps the preview and a follow-up read_doc on the same live-disk
// basis, so the line we report leads read_doc to the previewed text. Spans are
// clamped: a file edited since indexing may have shifted, and its stored offsets
// can run past the current length until the watcher re-ingests it.
func (s *vaultService) spanPreview(docID string, span core.Span) (snip string, startLine, endLine int) {
	b, err := s.rootFS.ReadFile(docID)
	if err != nil {
		return "", 0, 0
	}
	return previewIn(string(b), span)
}

// previewIn is spanPreview over already-read document text.
func previewIn(text string, span core.Span) (snip string, startLine, endLine int) {
	sp := clampSpan(span, len(text))
	return snippet(text, sp), lineOf(text, sp.Start), lineOf(text, sp.End)
}

// clampSpan bounds a stored span to the current document length (the file may
// have shrunk since it was indexed).
func clampSpan(sp core.Span, n int) core.Span {
	if sp.End > n {
		sp.End = n
	}
	if sp.Start > sp.End {
		sp.Start = sp.End
	}
	return sp
}

// lineOf returns the 1-based line number that byte offset off falls on.
func lineOf(text string, off int) int {
	if off > len(text) {
		off = len(text)
	}
	if off < 0 {
		off = 0
	}
	return 1 + strings.Count(text[:off], "\n")
}

// --- filesystem tools: list_docs / read_doc / write_doc / edit_doc / delete_doc ---
//
// A thin read/write interface over the watched vault folder, mirroring the shape
// of the host filesystem tools (Glob/Read/Write/Edit) so a model already fluent
// in those performs well here. Paths are absolute *within the vault* ("/" =
// vault root); vaultName maps them to the confined os.Root, which guarantees no
// operation escapes the tree. The write tools only touch the filesystem — they
// never index directly: the watcher notices the change and the reconciler
// indexes it a beat later, keeping the folder the sole sync entry point and the
// recalibration policy (which counts changes in the watch loop) intact.
// Searchability is therefore eventually-consistent: a caller that must confirm a
// write should re-search briefly rather than expect an instant hit.
//
// Convention (documented, not enforced here because MCP is stateless): read a
// document before overwriting/editing it. edit_doc's unique-old_string
// requirement is the safety net against blind edits.

const (
	readDocDefaultLimit  = 2000 // lines, matching the host Read tool's default
	listDocsDefaultLimit = 200  // entries
)

// listDocsInput / listDocsOutput / docEntry — list_docs.

type listDocsInput struct {
	Pattern string `json:"pattern,omitempty" jsonschema:"glob matched against the absolute vault path, e.g. /daily/*.md or /Research/**/*.md; omit to list every document"`
	Limit   int    `json:"limit,omitempty" jsonschema:"maximum entries to return (default 200)"`
}

type docEntry struct {
	Path     string `json:"path" jsonschema:"absolute vault path"`
	Bytes    int64  `json:"bytes" jsonschema:"file size in bytes"`
	Modified string `json:"modified" jsonschema:"last modified time, RFC3339"`
}

type listDocsOutput struct {
	Docs      []docEntry `json:"docs" jsonschema:"matches, most recently modified first"`
	Total     int        `json:"total" jsonschema:"total matches before limit was applied"`
	Truncated bool       `json:"truncated" jsonschema:"true when total exceeds the returned docs; narrow pattern or raise limit"`
}

// vaultGlob compiles a shell-style glob into a regexp matched against a
// slash-separated vault path. Supports `*` (any run of characters except `/`,
// within one path segment), `**` (zero or more whole path segments, so it
// matches across `/`), and `?` (exactly one character except `/`); everything
// else matches literally. Deliberately this small a subset — no character
// classes, no brace expansion — so a caller can predict what a pattern does
// without consulting shell-glob edge cases.
//
// `**` is handled per path segment, not per character: a naive char-by-char
// translation of "a/**/b" produces "a/.*b/", which still requires a literal
// '/' either side of the ".*" and so fails to match "a/b" itself (zero
// intervening segments) — exactly the case a running log's daily-file check
// (`/daily/**/*.md` matching a file directly in `/daily/`) depends on.
func vaultGlob(pattern string) (*regexp.Regexp, error) {
	segs := strings.Split(pattern, "/")
	var b strings.Builder
	b.WriteString("^")
	for i, seg := range segs {
		last := i == len(segs)-1
		if seg == "**" {
			if last {
				b.WriteString(".*")
			} else {
				b.WriteString("(?:[^/]+/)*") // zero or more full segments, each with its '/'
			}
			continue // already consumed its own separator; don't emit another
		}
		for _, r := range seg {
			switch r {
			case '*':
				b.WriteString("[^/]*")
			case '?':
				b.WriteString("[^/]")
			default:
				b.WriteString(regexp.QuoteMeta(string(r)))
			}
		}
		if !last {
			b.WriteString("/")
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// listDocs walks the vault via the confined os.Root filesystem (never the raw
// host path), so it can never see outside the tree, into hidden directories, or
// list a non-.md file the other tools couldn't touch anyway.
func (s *vaultService) listDocs(_ context.Context, _ *mcp.CallToolRequest, in listDocsInput) (*mcp.CallToolResult, listDocsOutput, error) {
	var match *regexp.Regexp
	if in.Pattern != "" {
		p := strings.TrimPrefix(in.Pattern, "/")
		re, err := vaultGlob(p)
		if err != nil {
			return nil, listDocsOutput{}, fmt.Errorf("invalid pattern %q: %w", in.Pattern, err)
		}
		match = re
	}

	type hit struct {
		rel     string
		size    int64
		modTime time.Time
	}
	var hits []hit
	err := fs.WalkDir(s.rootFS.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		if strings.HasPrefix(path.Base(p), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !corpus.IsIndexable(p) {
			return nil
		}
		if match != nil && !match.MatchString(p) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hits = append(hits, hit{rel: p, size: info.Size(), modTime: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, listDocsOutput{}, err
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].modTime.After(hits[j].modTime) })

	total := len(hits)
	limit := in.Limit
	if limit <= 0 {
		limit = listDocsDefaultLimit
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	docs := make([]docEntry, len(hits))
	var b strings.Builder
	fmt.Fprintf(&b, "%d document(s)", total)
	if total > len(hits) {
		fmt.Fprintf(&b, " (showing %d)", len(hits))
	}
	for i, h := range hits {
		docs[i] = docEntry{Path: "/" + h.rel, Bytes: h.size, Modified: h.modTime.Format(time.RFC3339)}
		fmt.Fprintf(&b, "\n%s\t%d bytes\t%s", docs[i].Path, docs[i].Bytes, docs[i].Modified)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: b.String()}}},
		listDocsOutput{Docs: docs, Total: total, Truncated: total > len(docs)}, nil
}

// --- read-before-overwrite tracking ---
//
// The host Read/Edit pair is safe because the harness is stateful: it refuses an
// Edit on a file the model has not read. MCP tools are stateless per call, but
// Streamable HTTP does carry identity — the client is issued an Mcp-Session-Id at
// initialize and echoes it on every request, which the SDK surfaces as
// req.Session.ID(). That is enough to reconstruct the same guarantee.
//
// What is tracked is not merely "this session read this path" but the content
// hash it saw. The vault is a directory a human edits concurrently (that is the
// whole point of the watcher), so read-before-write alone still permits:
//
//	t0  model reads version A
//	t1  human edits the file  -> version B
//	t2  model overwrites B with its edit of A   <- data loss, but it did read
//
// Comparing hashes catches both: no record means it never read the file, and a
// mismatch means the file moved under it.
//
// Scope: only whole-file overwrites are guarded. Creating a new file cannot
// require a prior read, append is exempt by design (that is what it is for), and
// edit_doc already carries its own assertion — old_string must match exactly and
// uniquely, so it can only replace text the caller demonstrably had.
//
// Fail open: a client in stateless mode, or one that omits the header, has no
// session ID. Writes are allowed with a warning rather than refused — this is a
// footgun guard, not a security boundary (the server has no auth at all).

// readTTL is how long a session's recorded reads stay valid. Sweeping is lazy —
// the state is a few hashes per client and clients are few — so expiry only runs
// when a write happens to notice the sweep interval has elapsed.
const (
	readTTL       = time.Hour
	readSweepIval = 10 * time.Minute
)

type sessionReads struct {
	seen map[string]string // vault-relative path -> sha256 of the whole file as read
	at   time.Time         // last touched; drives lazy expiry
}

// readState records, per MCP session, the content hash of each document that
// session has read. Safe for concurrent use.
type readState struct {
	mu        sync.Mutex
	sessions  map[string]*sessionReads
	lastSweep time.Time
}

func newReadState() *readState {
	return &readState{sessions: map[string]*sessionReads{}}
}

// note records that sess observed name with content hash sum.
func (r *readState) note(sess, name, sum string) {
	if sess == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[sess]
	if s == nil {
		s = &sessionReads{seen: map[string]string{}}
		r.sessions[sess] = s
	}
	s.seen[name] = sum
	s.at = time.Now()
}

// saw reports the hash sess last observed for name, and whether it has one.
func (r *readState) saw(sess, name string) (string, bool) {
	if sess == "" {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[sess]
	if s == nil {
		return "", false
	}
	s.at = time.Now()
	sum, ok := s.seen[name]
	return sum, ok
}

// sweep drops sessions untouched for longer than readTTL. Cheap and lazy: it
// no-ops unless readSweepIval has passed since the last one.
func (r *readState) sweep() {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if now.Sub(r.lastSweep) < readSweepIval {
		return
	}
	r.lastSweep = now
	for id, s := range r.sessions {
		if now.Sub(s.at) > readTTL {
			delete(r.sessions, id)
		}
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// sessionOf returns the MCP session ID for a request, or "" when there is none
// (stateless transport, or a direct call in tests).
func sessionOf(req *mcp.CallToolRequest) string {
	if req == nil || req.Session == nil {
		return ""
	}
	return req.Session.ID()
}

// guardOverwrite enforces read-before-overwrite for a whole-file write. It
// returns nil when the write may proceed: the file is new, the session is
// unidentifiable (fail open), or the session read exactly the bytes now on disk.
func (s *vaultService) guardOverwrite(sess, name, apiPath string) error {
	s.reads.sweep()
	cur, err := s.rootFS.ReadFile(name)
	if err != nil {
		return nil // no existing file to clobber (or unreadable) — creation is fine
	}
	if sess == "" {
		log.Printf("write_doc %s: no MCP session id; skipping read-before-overwrite check", apiPath)
		return nil
	}
	sum, ok := s.reads.saw(sess, name)
	if !ok {
		return fmt.Errorf("%s already exists and this session has not read it: call read_doc first, "+
			"or set append to add to it without replacing it", apiPath)
	}
	if now := sha256Hex(cur); now != sum {
		return fmt.Errorf("%s changed on disk since you read it: call read_doc again and redo the "+
			"change against the current text (use edit_doc to replace just the part you mean)", apiPath)
	}
	return nil
}

type readDocInput struct {
	Path   string `json:"path" jsonschema:"absolute vault path of the document, e.g. /Research/2026-07-14-topic.md"`
	Offset int    `json:"offset,omitempty" jsonschema:"1-based line to start reading from (default 1)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"maximum number of lines to read (default 2000)"`
}
type readDocOutput struct {
	Path       string `json:"path" jsonschema:"the absolute vault path read"`
	Content    string `json:"content" jsonschema:"the requested lines, verbatim — exactly the bytes in the file, safe to pass back to edit_doc"`
	StartLine  int    `json:"start_line" jsonschema:"1-based line of the first returned line"`
	EndLine    int    `json:"end_line" jsonschema:"1-based line of the last returned line"`
	TotalLines int    `json:"total_lines" jsonschema:"total number of lines in the document"`
}

func (s *vaultService) readDoc(_ context.Context, req *mcp.CallToolRequest, in readDocInput) (*mcp.CallToolResult, readDocOutput, error) {
	name, err := vaultName(in.Path)
	if err != nil {
		return nil, readDocOutput{}, err
	}
	b, err := s.rootFS.ReadFile(name)
	if err != nil {
		return nil, readDocOutput{}, err
	}
	// Record the whole-file hash, not the returned window: a later overwrite
	// replaces the entire document, so that is what must be unchanged.
	s.reads.note(sessionOf(req), name, sha256Hex(b))
	lines := strings.Split(string(b), "\n")
	// A trailing newline yields a final empty element; drop it so line counts
	// match what an editor shows. Remember whether it was there so the slice we
	// return can be reassembled byte-for-byte.
	trailingNL := false
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
		trailingNL = true
	}
	total := len(lines)

	start := in.Offset
	if start <= 0 {
		start = 1
	}
	limit := in.Limit
	if limit <= 0 {
		limit = readDocDefaultLimit
	}
	if start > total {
		start = total + 1 // nothing to return
	}
	end := start + limit - 1
	if end > total {
		end = total
	}

	// Verbatim: the returned text is exactly the bytes on disk for [start,end],
	// so it can be passed straight back as edit_doc's old_string or spliced into
	// write_doc without any un-prefixing. Position is reported out-of-band in
	// StartLine/EndLine/TotalLines — never mixed into the content, which would
	// make every read a corrupting round trip.
	var content string
	if start <= end {
		content = strings.Join(lines[start-1:end], "\n")
		// Re-attach the newline that Split consumed: there is one after the last
		// returned line whenever another line follows it, or when the file itself
		// ended with a newline.
		if end < total || trailingNL {
			content += "\n"
		}
	}
	out := readDocOutput{Path: in.Path, Content: content, StartLine: start, EndLine: end, TotalLines: total}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: content}}}, out, nil
}

type writeDocInput struct {
	Path    string `json:"path" jsonschema:"absolute vault path of the .md document, e.g. /Research/2026-07-14-topic.md"`
	Content string `json:"content" jsonschema:"markdown content: the whole document, or the fragment to add when append is true"`
	Append  bool   `json:"append,omitempty" jsonschema:"append content to the end of the document instead of overwriting it, creating it if absent"`
}
type writeDocOutput struct {
	Path string `json:"path" jsonschema:"the absolute vault path written"`
}

func (s *vaultService) writeDoc(_ context.Context, req *mcp.CallToolRequest, in writeDocInput) (*mcp.CallToolResult, writeDocOutput, error) {
	name, err := vaultName(in.Path)
	if err != nil {
		return nil, writeDocOutput{}, err
	}
	sess := sessionOf(req)
	// Only a whole-file overwrite can destroy text the caller never saw; append
	// and creation are safe by construction.
	if !in.Append {
		if err := s.guardOverwrite(sess, name, in.Path); err != nil {
			return nil, writeDocOutput{}, err
		}
	}
	if dir := filepath.Dir(name); dir != "." {
		if err := s.rootFS.MkdirAll(dir, 0o755); err != nil {
			return nil, writeDocOutput{}, err
		}
	}
	verb := "Wrote"
	if in.Append {
		// Append exists so growing a document (a running log, a note you add to)
		// doesn't require reading the whole thing back and rewriting it — a
		// round trip that costs context and risks clobbering concurrent edits.
		if err := s.appendFile(name, in.Content); err != nil {
			return nil, writeDocOutput{}, err
		}
		verb = "Appended to"
	} else if err := s.rootFS.WriteFile(name, []byte(in.Content), 0o644); err != nil {
		return nil, writeDocOutput{}, err
	}
	// This session now knows the current contents, so a further write needs no
	// re-read. Re-reading from disk keeps append correct too (its result is the
	// old text plus the fragment, not in.Content).
	if b, err := s.rootFS.ReadFile(name); err == nil {
		s.reads.note(sess, name, sha256Hex(b))
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{
		Text: fmt.Sprintf("%s %s (searchable shortly)", verb, in.Path),
	}}}, writeDocOutput{Path: in.Path}, nil
}

// appendFile adds content to the end of name, creating it if absent. It inserts
// a newline first when the existing file does not end with one, so an append
// never silently glues itself onto the last line.
func (s *vaultService) appendFile(name, content string) error {
	f, err := s.rootFS.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if end > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], end-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			content = "\n" + content
		}
	}
	_, err = f.Write([]byte(content))
	return err
}

type editDocInput struct {
	Path       string `json:"path" jsonschema:"absolute vault path of the .md document to edit"`
	OldString  string `json:"old_string" jsonschema:"exact text to replace (must be unique unless replace_all)"`
	NewString  string `json:"new_string" jsonschema:"text to replace it with"`
	ReplaceAll bool   `json:"replace_all,omitempty" jsonschema:"replace every occurrence instead of requiring a unique match"`
}
type editDocOutput struct {
	Path         string `json:"path" jsonschema:"the absolute vault path edited"`
	Replacements int    `json:"replacements" jsonschema:"number of occurrences replaced"`
}

func (s *vaultService) editDoc(_ context.Context, req *mcp.CallToolRequest, in editDocInput) (*mcp.CallToolResult, editDocOutput, error) {
	name, err := vaultName(in.Path)
	if err != nil {
		return nil, editDocOutput{}, err
	}
	if in.OldString == "" {
		return nil, editDocOutput{}, fmt.Errorf("old_string is required")
	}
	if in.OldString == in.NewString {
		return nil, editDocOutput{}, fmt.Errorf("old_string and new_string are identical")
	}
	b, err := s.rootFS.ReadFile(name)
	if err != nil {
		return nil, editDocOutput{}, err
	}
	text := string(b)
	n := strings.Count(text, in.OldString)
	if n == 0 {
		return nil, editDocOutput{}, fmt.Errorf("old_string not found in %s", in.Path)
	}
	var updated string
	if in.ReplaceAll {
		updated = strings.ReplaceAll(text, in.OldString, in.NewString)
	} else {
		if n > 1 {
			return nil, editDocOutput{}, fmt.Errorf("old_string is not unique in %s (%d matches); make it more specific or set replace_all", in.Path, n)
		}
		updated = strings.Replace(text, in.OldString, in.NewString, 1)
		n = 1
	}
	if err := s.rootFS.WriteFile(name, []byte(updated), 0o644); err != nil {
		return nil, editDocOutput{}, err
	}
	// old_string matched, so this session demonstrably had the current text;
	// record the result so a following overwrite isn't blocked by its own edit.
	s.reads.note(sessionOf(req), name, sha256Hex([]byte(updated)))
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{
		Text: fmt.Sprintf("Edited %s (%d replacement(s))", in.Path, n),
	}}}, editDocOutput{Path: in.Path, Replacements: n}, nil
}

type deleteDocInput struct {
	Path string `json:"path" jsonschema:"absolute vault path of the document to delete"`
}
type deleteDocOutput struct {
	Path string `json:"path" jsonschema:"the absolute vault path deleted"`
}

func (s *vaultService) deleteDoc(_ context.Context, _ *mcp.CallToolRequest, in deleteDocInput) (*mcp.CallToolResult, deleteDocOutput, error) {
	name, err := vaultName(in.Path)
	if err != nil {
		return nil, deleteDocOutput{}, err
	}
	if err := s.rootFS.Remove(name); err != nil {
		return nil, deleteDocOutput{}, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{
		Text: fmt.Sprintf("Deleted %s", in.Path),
	}}}, deleteDocOutput{Path: in.Path}, nil
}

// vaultName validates a caller-supplied vault path and returns the name to pass
// to the confined os.Root. Paths are absolute within the vault ("/" = the vault
// root); os.Root is the actual guard against escaping the tree (via "..", an
// absolute host path, or a symlink pointing out). On top of that safety this
// enforces policy — only .md files are addressable and hidden components
// (.obsidian, .git, …) are refused — so the tools match what the indexer indexes
// and cannot touch dotfile config trees.
//
// This is a trusted small-team tool: os.Root notes it does not fully defend
// against TOCTOU races on some platforms, which we accept here.
func vaultName(p string) (string, error) {
	if p == "" || !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path must be absolute within the vault (start with '/'): %q", p)
	}
	// POSIX cleaning on the logical vault path: for an absolute path filepath's
	// Clean clamps any ".." at the root, so it cannot express a location outside
	// the vault; os.Root re-checks regardless.
	clean := path.Clean(p)
	name := strings.TrimPrefix(clean, "/")
	if name == "" || name == "." {
		return "", fmt.Errorf("path must name a file, not the vault root: %q", p)
	}
	if !corpus.IsIndexable(name) {
		return "", fmt.Errorf("only .md files are addressable: %q", p)
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return "", fmt.Errorf("hidden paths are not addressable: %q", p)
		}
	}
	return filepath.FromSlash(name), nil
}
