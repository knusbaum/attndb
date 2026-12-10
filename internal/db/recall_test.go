package db

import (
	"context"
	"fmt"
	"testing"

	"github.com/kjn/attndb/internal/core"
	"github.com/kjn/attndb/internal/pass"
	"github.com/kjn/attndb/internal/store"
)

// scriptedPass is a pass whose candidates are fixed and pre-sorted best first.
// It records the floor it was asked for, and can run a hook during recall (to
// interleave a recalibration with a search).
type scriptedPass struct {
	name     string
	weight   float64
	cands    []core.Candidate
	floor    float32
	queried  bool
	onRecall func()
}

func (p *scriptedPass) Name() string                                  { return p.name }
func (p *scriptedPass) Weight() float64                               { return p.weight }
func (p *scriptedPass) Ingest(context.Context, []core.Document) error { return nil }
func (p *scriptedPass) Delete(context.Context, string) error          { return nil }
func (p *scriptedPass) Stamps(context.Context) (map[string]store.DocStamp, error) {
	return nil, nil
}
func (p *scriptedPass) Deposits(_ context.Context, _ core.Query, k int) ([]core.Candidate, error) {
	return p.cands[:min(k, len(p.cands))], nil
}
func (p *scriptedPass) DepositsAbove(_ context.Context, _ core.Query, floor float32) ([]core.Candidate, error) {
	p.queried, p.floor = true, floor
	if p.onRecall != nil {
		p.onRecall()
	}
	var out []core.Candidate
	for _, c := range p.cands {
		if c.Score >= floor {
			out = append(out, c)
		}
	}
	return out, nil
}

// descending returns n candidates in doc, one per disjoint 10-byte span, with
// raw scores falling linearly from hi toward 0.
func descending(doc string, n int, hi float32) []core.Candidate {
	out := make([]core.Candidate, n)
	for i := range out {
		out[i] = core.Candidate{
			DocID: doc,
			Span:  core.Span{Start: 10 * i, End: 10*i + 9},
			Score: hi * float32(n-i) / float32(n),
		}
	}
	return out
}

// recalled is how many candidates a pass contributed to one search.
func recalled(t *testing.T, d *DB, passName string) int {
	t.Helper()
	exp, err := d.Explain(context.Background(), core.Query{Text: "q"}, 0)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	for _, pe := range exp.Passes {
		if pe.Pass == passName {
			return len(pe.Cands)
		}
	}
	t.Fatalf("pass %s not in explanation", passName)
	return 0
}

func unitCalib(names ...string) Calibration {
	c := Calibration{}
	for _, n := range names {
		c[n] = PassCalib{Lo: 0, Hi: 1}
	}
	return c
}

func TestRecallStopsBelowEpsilon(t *testing.T) {
	// 1000 candidates with raw = norm = (1000-i)/1000. Weight 0.5, epsilon
	// 0.2: keep while 0.5*norm >= 0.2, i.e. norm >= 0.4, which is the first
	// 601 candidates (i = 0..600).
	p := &scriptedPass{name: "p", weight: 0.5, cands: descending("a", 1000, 1)}
	d := New([]pass.Pass{p}, WithEpsilon(0.2))
	d.SetCalibration(unitCalib("p"))

	if got := recalled(t, d, "p"); got != 601 {
		t.Fatalf("recalled %d candidates, want 601", got)
	}
	// The cutoff reaches the store as a raw floor just under 0.4, so the
	// store does the cutting, not the caller.
	if p.floor > 0.4 || p.floor < 0.399 {
		t.Fatalf("floor = %v, want just under 0.4", p.floor)
	}
}

func TestRecallEpsilonZeroReadsEverything(t *testing.T) {
	// The last candidates have tiny positive contributions; with epsilon 0
	// all count, and no floor is sent.
	p := &scriptedPass{name: "p", weight: 1, cands: descending("a", 300, 1)}
	d := New([]pass.Pass{p}, WithEpsilon(0))
	d.SetCalibration(unitCalib("p"))

	if got := recalled(t, d, "p"); got != 300 {
		t.Fatalf("recalled %d candidates, want all 300", got)
	}
	if p.floor != store.NoFloor {
		t.Fatalf("floor = %v, want NoFloor", p.floor)
	}
}

func TestRecallBelowFloorContributesNothing(t *testing.T) {
	// Raw scores 1.0..0.001, calibrated floor at 0.5: everything under the
	// floor normalizes to exactly 0, so with any epsilon > 0 recall stops at
	// the floor even though the pass has more candidates.
	p := &scriptedPass{name: "p", weight: 1, cands: descending("a", 1000, 1)}
	d := New([]pass.Pass{p}, WithEpsilon(1e-9))
	d.SetCalibration(Calibration{"p": {Lo: 0.5, Hi: 1}})

	if got := recalled(t, d, "p"); got != 500 {
		// raw > 0.5 for i = 0..499; raw == 0.5 at i = 500 normalizes to 0.
		t.Fatalf("recalled %d candidates, want 500", got)
	}
}

func TestRecallSkipsPassThatCannotReachEpsilon(t *testing.T) {
	// Weight 0.005 with epsilon 0.01: even a perfect score contributes 0.005,
	// so the pass is not queried at all.
	p := &scriptedPass{name: "p", weight: 0.005, cands: descending("a", 10, 1)}
	d := New([]pass.Pass{p}, WithEpsilon(0.01))
	d.SetCalibration(unitCalib("p"))

	if got := recalled(t, d, "p"); got != 0 || p.queried {
		t.Fatalf("recalled %d (queried %v), want 0 and no query", got, p.queried)
	}
}

func TestRecallUncalibratedUsesRecallK(t *testing.T) {
	p := &scriptedPass{name: "p", weight: 1, cands: descending("a", 1000, 1)}
	d := New([]pass.Pass{p}, WithRecallK(37), WithEpsilon(0))

	if got := recalled(t, d, "p"); got != 37 {
		t.Fatalf("uncalibrated pass recalled %d, want recallK=37", got)
	}
}

func TestRecallUsesOneCalibrationPerSearch(t *testing.T) {
	// Swap the calibration mid-search to one whose floor (Lo=0.9) would cut
	// recall almost to nothing. The search must judge every candidate against
	// the calibration it started with (Lo=0), so it still recalls to epsilon.
	p := &scriptedPass{name: "p", weight: 1, cands: descending("a", 1000, 1)}
	d := New([]pass.Pass{p}, WithEpsilon(0.25))
	d.SetCalibration(unitCalib("p"))
	p.onRecall = func() { d.SetCalibration(Calibration{"p": {Lo: 0.9, Hi: 1}}) }

	if got := recalled(t, d, "p"); got != 751 {
		// norm >= 0.25 for raw >= 0.25: i = 0..750.
		t.Fatalf("recalled %d candidates, want 751 (calibration swapped mid-search?)", got)
	}
}

// TestSearchDocsOneResultPerDoc checks that a document with many strong
// regions takes one slot in SearchDocs while it would fill every slot in
// Search, and that per-document peaks and pass hits are reported.
func TestSearchDocsOneResultPerDoc(t *testing.T) {
	var cands []core.Candidate
	for i := 0; i < 5; i++ { // doc "big": five strong, disjoint regions
		cands = append(cands, core.Candidate{DocID: "big", Span: core.Span{Start: 100 * i, End: 100*i + 50}, Score: 0.9 - 0.01*float32(i)})
	}
	cands = append(cands,
		core.Candidate{DocID: "mid", Span: core.Span{Start: 0, End: 50}, Score: 0.6},
		core.Candidate{DocID: "low", Span: core.Span{Start: 0, End: 50}, Score: 0.3},
	)
	tok := &scriptedPass{name: "tok", weight: 1, cands: cands}
	whole := &scriptedPass{name: "doc", weight: 0.25, cands: []core.Candidate{
		{DocID: "mid", Span: core.Span{Start: 0, End: 1000}, Score: 0.5},
	}}
	d := New([]pass.Pass{tok, whole}, WithEpsilon(0))
	d.SetCalibration(unitCalib("tok", "doc"))
	ctx := context.Background()

	spans, err := d.Search(ctx, core.Query{Text: "q"}, 3)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	for _, r := range spans {
		if r.DocID != "big" {
			t.Fatalf("precondition: expected span search top 3 all from big, got %+v", spans)
		}
	}

	docs, err := d.SearchDocs(ctx, core.Query{Text: "q"}, 3)
	if err != nil {
		t.Fatalf("search docs: %v", err)
	}
	var order []string
	for _, r := range docs {
		order = append(order, r.DocID)
	}
	if fmt.Sprint(order) != "[big mid low]" {
		t.Fatalf("doc order = %v, want [big mid low]", order)
	}
	big, mid := docs[0], docs[1]
	if len(big.Peaks) != 5 || big.Peaks[0].Score != big.Score {
		t.Fatalf("big: want 5 peaks led by the doc score, got score %v peaks %+v", big.Score, big.Peaks)
	}
	for i := 1; i < len(big.Peaks); i++ {
		if big.Peaks[i].Score > big.Peaks[i-1].Score {
			t.Fatalf("big peaks not best first: %+v", big.Peaks)
		}
	}
	if big.PassHits["tok"] != 5 || big.PassHits["doc"] != 0 {
		t.Fatalf("big pass hits = %v, want tok=5 doc=0", big.PassHits)
	}
	if mid.PassHits["tok"] != 1 || mid.PassHits["doc"] != 1 {
		t.Fatalf("mid pass hits = %v, want tok=1 doc=1", mid.PassHits)
	}
	// mid's whole-doc deposit spans 0-1000 under its one tok match at 0-50:
	// the peak on the match carries both passes; the rest of the document is
	// whole-doc prior only.
	var onMatch, priorOnly int
	for _, pk := range mid.Peaks {
		switch fmt.Sprint(pk.Passes) {
		case "[doc tok]":
			onMatch++
		case "[doc]":
			priorOnly++
		default:
			t.Fatalf("mid peak %+v: unexpected passes", pk)
		}
	}
	if onMatch != 1 || priorOnly == 0 {
		t.Fatalf("mid peaks: %d on the match, %d prior-only; want 1 and >0 (%+v)", onMatch, priorOnly, mid.Peaks)
	}
	if mid.Peaks[0].Span != (core.Span{Start: 0, End: 50}) {
		t.Fatalf("mid best peak = %v, want the tok match 0-50", mid.Peaks[0].Span)
	}

	if docs, _ := d.SearchDocs(ctx, core.Query{Text: "q"}, 1); len(docs) != 1 || docs[0].DocID != "big" {
		t.Fatalf("limit 1: got %+v", docs)
	}
}
