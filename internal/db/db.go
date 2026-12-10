// Package db composes passes into a searchable database. Search collects each
// pass's scored intervals, normalizes them per pass, deposits them (weighted) on
// a per-document heatmap, and returns the accumulated peaks.
package db

import (
	"context"
	"fmt"
	"math"
	"sort"
	"sync"

	"github.com/kjn/attndb/internal/core"
	"github.com/kjn/attndb/internal/heat"
	"github.com/kjn/attndb/internal/pass"
	"github.com/kjn/attndb/internal/store"
)

// DB is a multi-pass database.
type DB struct {
	passes []pass.Pass
	norm   heat.Normalizer // default normalizer (per-query min-max)

	// passNorm is the per-pass calibrated override. It is swapped wholesale by
	// SetCalibration (e.g. a background recalibration in the live server) while
	// Search reads it concurrently, so both go through normMu.
	normMu   sync.RWMutex
	passNorm map[string]heat.Normalizer

	recallK      int
	epsilon      float64
	peakFraction float64
}

// PassCalib is a pass's calibrated score range: Lo is the noise floor, Hi a
// strong-match level. Raw scores are mapped (s-Lo)/(Hi-Lo), clamped to [0,1].
type PassCalib struct {
	Lo float64 `json:"lo"`
	Hi float64 `json:"hi"`
}

// Calibration maps pass name -> calibrated range.
type Calibration map[string]PassCalib

// Option configures a DB.
type Option func(*DB)

// WithNormalizer sets the per-pass score normalizer (default heat.MinMax).
func WithNormalizer(n heat.Normalizer) Option { return func(d *DB) { d.norm = n } }

// WithRecallK sets how many deposits each pass contributes when the pass is
// not calibrated (default 50). It also bounds calibration's own probes.
// Calibrated passes are recalled by contribution instead; see WithEpsilon.
func WithRecallK(k int) Option { return func(d *DB) { d.recallK = k } }

// WithEpsilon sets the recall cutoff for calibrated passes (default 0.01):
// every candidate whose contribution (pass weight times calibrated score) is
// at least epsilon is recalled, however deep in the ranking. 0 recalls every
// candidate.
func WithEpsilon(e float64) Option { return func(d *DB) { d.epsilon = e } }

// WithPeakFraction sets how far peak regions grow around their maximum (default 0.5).
func WithPeakFraction(f float64) Option { return func(d *DB) { d.peakFraction = f } }

// New composes passes into a DB.
func New(passes []pass.Pass, opts ...Option) *DB {
	d := &DB{
		passes:       passes,
		norm:         heat.MinMax{},
		recallK:      50,
		epsilon:      0.01,
		peakFraction: 0.5,
	}
	for _, o := range opts {
		o(d)
	}
	return d
}

// SetCalibration installs calibrated affine normalizers per pass (replacing the
// default per-query min-max for those passes).
func (d *DB) SetCalibration(c Calibration) {
	m := make(map[string]heat.Normalizer, len(c))
	for name, pc := range c {
		m[name] = heat.Affine{Lo: pc.Lo, Hi: pc.Hi}
	}
	d.normMu.Lock()
	d.passNorm = m // atomic swap: never mutate the live map in place
	d.normMu.Unlock()
}

// Ingest runs every pass over the documents.
func (d *DB) Ingest(ctx context.Context, docs []core.Document) error {
	for _, p := range d.passes {
		if err := p.Ingest(ctx, docs); err != nil {
			return fmt.Errorf("ingest pass %s: %w", p.Name(), err)
		}
	}
	return nil
}

// Delete removes every record for the given documents from all passes. Combined
// with Ingest it re-indexes a changed file (Delete then Ingest); alone it drops
// a deleted one. Point IDs are span-derived, so a bare re-Ingest would orphan
// the old version's spans — always Delete first when a document's text changed.
func (d *DB) Delete(ctx context.Context, docIDs []string) error {
	for _, p := range d.passes {
		for _, id := range docIDs {
			if err := p.Delete(ctx, id); err != nil {
				return fmt.Errorf("delete pass %s (doc %s): %w", p.Name(), id, err)
			}
		}
	}
	return nil
}

// Stamps returns the index-of-record for change detection: per doc_id, the
// mtime/sha recorded at ingest. It reads from the whole-doc pass ("doc") when
// present — one point per doc, the cheapest to scroll — else the first pass.
// All of a doc's points carry the same stamp, so the choice only affects cost.
func (d *DB) Stamps(ctx context.Context) (map[string]store.DocStamp, error) {
	src := d.passes[0]
	for _, p := range d.passes {
		if p.Name() == "doc" {
			src = p
			break
		}
	}
	return src.Stamps(ctx)
}

// Search collects deposits from every pass, normalizes per pass, accumulates the
// heatmap, and returns ranked peaks.
func (d *DB) Search(ctx context.Context, q core.Query, limit int) ([]core.Result, error) {
	deposits, _, err := d.gather(ctx, q)
	if err != nil {
		return nil, err
	}
	return d.fuse(deposits, limit), nil
}

// gather runs every pass, normalizes its candidates per pass, and turns them
// into weighted heatmap deposits. It is the single source of truth shared by
// Search (which discards the per-pass detail) and Explain (which surfaces it).
//
// A calibrated pass contributes every candidate whose contribution is at
// least epsilon (recallCalibrated). An uncalibrated pass falls back to the top
// recallK, since its per-query min-max scores have no fixed floor to cut at.
func (d *DB) gather(ctx context.Context, q core.Query) ([]heat.Deposit, []PassExplain, error) {
	// One calibration for the whole search: a background recalibration can
	// swap it mid-query, and the recall cutoff must judge every page against
	// the same scale.
	d.normMu.RLock()
	calib := d.passNorm
	d.normMu.RUnlock()

	var deposits []heat.Deposit
	ex := make([]PassExplain, 0, len(d.passes))
	for _, p := range d.passes {
		w := p.Weight()
		pe := PassExplain{Pass: p.Name(), Weight: w}
		var cands []core.Candidate
		var norm []float64
		if n, ok := calib[p.Name()]; ok {
			var err error
			cands, norm, err = d.recallCalibrated(ctx, p, q, n, w)
			if err != nil {
				return nil, nil, fmt.Errorf("recall %s: %w", p.Name(), err)
			}
		} else {
			var err error
			cands, err = p.Deposits(ctx, q, d.recallK)
			if err != nil {
				return nil, nil, fmt.Errorf("deposits %s: %w", p.Name(), err)
			}
			norm = d.norm.Normalize(rawScores(cands))
		}
		for i, c := range cands {
			contrib := w * norm[i]
			deposits = append(deposits, heat.Deposit{DocID: c.DocID, Span: c.Span, Weight: contrib})
			pe.Cands = append(pe.Cands, ExplainCand{
				DocID: c.DocID, Span: c.Span, Raw: float64(c.Score), Norm: norm[i], Contribution: contrib,
			})
		}
		ex = append(ex, pe)
	}
	return deposits, ex, nil
}

// recallCalibrated returns p's candidates whose contribution (weight times
// calibrated score) is at least epsilon. The calibrated score is monotonic in
// the raw score, so the cutoff is a raw-score floor, which the pass hands to
// the store: one query per pass, however many candidates qualify. The exact
// contribution test is re-applied here, so the floor only has to be no higher
// than the true cutoff. Epsilon 0 reads every candidate. Overlap between a
// pass's chunks is deliberately ignored.
func (d *DB) recallCalibrated(ctx context.Context, p pass.Pass, q core.Query, n heat.Normalizer, w float64) ([]core.Candidate, []float64, error) {
	floor := store.NoFloor
	if d.epsilon > 0 {
		f, ok := rawFloor(n, d.epsilon, w)
		if !ok {
			return nil, nil, nil // nothing in this pass can reach epsilon
		}
		floor = f
	}
	all, err := p.DepositsAbove(ctx, q, floor)
	if err != nil {
		return nil, nil, err
	}
	norm := n.Normalize(rawScores(all))
	cands := all[:0]
	kept := norm[:0]
	for i, c := range all {
		if w*norm[i] >= d.epsilon {
			cands = append(cands, c)
			kept = append(kept, norm[i])
		}
	}
	return cands, kept, nil
}

// rawFloor inverts a calibrated normalizer: the lowest raw score whose
// contribution w*norm can reach eps. ok is false when no raw score can (the
// weight is too small, or the calibration is degenerate). The floor is nudged
// down slightly so float32 rounding in the store can't drop a candidate that
// passes the exact test.
func rawFloor(n heat.Normalizer, eps, w float64) (float32, bool) {
	a, ok := n.(heat.Affine)
	if !ok {
		return store.NoFloor, true // unknown shape: read everything, filter after
	}
	need := eps / w
	if w <= 0 || need > 1 || a.Hi <= a.Lo {
		return 0, false
	}
	raw := a.Lo + need*(a.Hi-a.Lo)
	return float32(raw - 1e-6*(math.Abs(raw)+1)), true
}

func rawScores(cands []core.Candidate) []float64 {
	raw := make([]float64, len(cands))
	for i, c := range cands {
		raw[i] = float64(c.Score)
	}
	return raw
}

// fuse accumulates deposits into per-document peaks and returns the top results.
func (d *DB) fuse(deposits []heat.Deposit, limit int) []core.Result {
	peaks := heat.Accumulate(deposits, d.peakFraction)
	results := make([]core.Result, 0, len(peaks))
	for _, pk := range peaks {
		results = append(results, core.Result{
			DocID: pk.DocID,
			Span:  pk.Span,
			Score: float32(pk.Score),
		})
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].Score > results[j].Score })
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results
}

// DocResult is a document-level search hit: every heatmap peak the query
// raised in one document, scored by its best peak.
type DocResult struct {
	DocID string
	Score float32 // the best peak's score
	// Peaks are all of the document's peaks, best first (Peaks[0].Score ==
	// Score).
	Peaks []DocPeak
	// PassHits counts, per pass name, the recalled candidates in this
	// document that contributed weight (> 0) to the heatmap.
	PassHits map[string]int
}

// DocPeak is one heatmap peak within a DocResult.
type DocPeak struct {
	Span  core.Span
	Score float32
	// Passes names (sorted) every pass with a contributing candidate that
	// overlaps this peak: the evidence behind it. A peak backed only by a
	// whole-document pass is that pass's flat prior, not a located match.
	Passes []string
}

// SearchDocs runs the same recall and fusion as Search, then returns one
// result per document, ranked by each document's best peak, instead of
// ranking peaks globally. A document with many strong spans therefore fills
// one slot rather than crowding every other document out of the results.
func (d *DB) SearchDocs(ctx context.Context, q core.Query, limit int) ([]DocResult, error) {
	deposits, ex, err := d.gather(ctx, q)
	if err != nil {
		return nil, err
	}
	byDoc := map[string]*DocResult{}
	for _, r := range d.fuse(deposits, 0) { // all peaks, best first
		dr := byDoc[r.DocID]
		if dr == nil {
			dr = &DocResult{DocID: r.DocID, Score: r.Score, PassHits: map[string]int{}}
			byDoc[r.DocID] = dr
		}
		dr.Peaks = append(dr.Peaks, DocPeak{Span: r.Span, Score: r.Score})
	}
	for _, pe := range ex {
		for _, c := range pe.Cands {
			dr := byDoc[c.DocID]
			if dr == nil || c.Contribution <= 0 {
				continue
			}
			dr.PassHits[pe.Pass]++
			for i := range dr.Peaks {
				pk := &dr.Peaks[i]
				if c.Span.Overlaps(pk.Span) && !contains(pk.Passes, pe.Pass) {
					pk.Passes = append(pk.Passes, pe.Pass)
				}
			}
		}
	}
	out := make([]DocResult, 0, len(byDoc))
	for _, dr := range byDoc {
		for i := range dr.Peaks {
			sort.Strings(dr.Peaks[i].Passes)
		}
		out = append(out, *dr)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].DocID < out[j].DocID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// PassExplain is one pass's contribution to a query: its weight and the
// candidates it recalled (with raw, normalized, and weighted scores).
type PassExplain struct {
	Pass   string
	Weight float64
	Cands  []ExplainCand
}

// ExplainCand is a single recalled candidate with its score at each stage.
type ExplainCand struct {
	DocID        string
	Span         core.Span
	Raw          float64 // pass's native likeness (cosine / MaxSim)
	Norm         float64 // after the pass normalizer (0..1)
	Contribution float64 // Weight * Norm — what actually lands on the heatmap
}

// Explanation is the per-pass breakdown plus the fused results for one query.
type Explanation struct {
	Passes []PassExplain
	Peaks  []core.Result
}

// Explain runs a query like Search but returns the per-pass candidate breakdown
// alongside the fused results, so retrieval can be debugged and tuned.
func (d *DB) Explain(ctx context.Context, q core.Query, limit int) (*Explanation, error) {
	deposits, ex, err := d.gather(ctx, q)
	if err != nil {
		return nil, err
	}
	return &Explanation{Passes: ex, Peaks: d.fuse(deposits, limit)}, nil
}

// Calibrate estimates a per-pass score range from two query sets that anchor the
// ends independently: HI = high percentile of the best score per POSITIVE query
// (in-corpus text — what a strong match looks like), LO = high percentile of the
// best score per NEGATIVE query (random unrelated queries — the noise ceiling).
// Calibrating LO from unrelated queries instead of from the positives' own
// candidates avoids an artificially narrow range: if every probe is exact corpus
// text, even "middling" candidates score high and the floor lands above what real
// paraphrased queries reach, zeroing the pass. Run once at ingest.
func (d *DB) Calibrate(ctx context.Context, positives, negatives []string) (Calibration, error) {
	// tops[set][pass] = best candidate score per query in that set.
	collect := func(samples []string) (map[string][]float64, error) {
		tops := map[string][]float64{}
		for _, q := range samples {
			for _, p := range d.passes {
				cands, err := p.Deposits(ctx, core.Query{Text: q}, d.recallK)
				if err != nil {
					return nil, fmt.Errorf("calibrate %s: %w", p.Name(), err)
				}
				if len(cands) == 0 {
					continue
				}
				top := math.Inf(-1)
				for _, c := range cands {
					if s := float64(c.Score); s > top {
						top = s
					}
				}
				tops[p.Name()] = append(tops[p.Name()], top)
			}
		}
		return tops, nil
	}
	posTops, err := collect(positives)
	if err != nil {
		return nil, err
	}
	negTops, err := collect(negatives)
	if err != nil {
		return nil, err
	}
	out := Calibration{}
	for _, p := range d.passes {
		pos := posTops[p.Name()]
		if len(pos) == 0 {
			continue
		}
		hi := percentile(pos, 0.9)               // strong-match level (in-corpus text)
		lo := percentile(negTops[p.Name()], 0.9) // noise ceiling (unrelated queries); 0 if none
		if hi <= lo {
			hi = lo + 1e-6
		}
		out[p.Name()] = PassCalib{Lo: lo, Hi: hi}
	}
	return out, nil
}

func percentile(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	return s[int(p*float64(len(s)-1))]
}
