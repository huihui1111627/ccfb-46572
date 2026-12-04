// Package web serves the single-page UI and the query/ingest/self-test APIs.
package web

import (
	"encoding/json"
	"fmt"
	"net/http"

	"aqengine/internal/engine"
	"aqengine/internal/engine/stats"
)

// Server holds the engine and HTTP routes.
type Server struct {
	e *engine.Engine
}

// Serve starts the HTTP server.
func Serve(e *engine.Engine, addr string) error {
	s := &Server{e: e}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/info", s.handleInfo)
	mux.HandleFunc("/api/query", s.handleQuery)       // full progressive result as JSON
	mux.HandleFunc("/api/query/stream", s.handleStream) // SSE: one event per round
	mux.HandleFunc("/api/exact", s.handleExact)
	mux.HandleFunc("/api/ingest", s.handleIngest)
	mux.HandleFunc("/api/strata", s.handleStrata)
	fmt.Printf("网页服务已启动: http://localhost%s\n", addr)
	return http.ListenAndServe(addr, mux)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	writeJSON(w, map[string]any{"ok": false, "error": msg})
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"sales_rows":      s.e.SalesRows(),
		"inbound_rows":    s.e.InboundRows(),
		"sales_sample":    s.e.SalesSampleRows(),
		"inbound_sample":  s.e.InboundSampleRows(),
		"sales_sample_pct": 100 * float64(s.e.SalesSampleRows()) / float64(s.e.SalesRows()),
		"num_towns":       engine.NumTowns,
		"num_cats":        engine.NumCats,
		"num_products":    engine.NumProds,
		"num_suppliers":   engine.NumSuppl,
		"first_year":      engine.FirstYear,
		"num_years":       engine.NumYears,
		"small_towns":     engine.SmallTowns,
	})
}

func (s *Server) handleQuery(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeRequest(w, r)
	if !ok {
		return
	}
	res, err := s.e.RunApprox(req, nil)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, res)
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeRequest(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	fl, _ := w.(http.Flusher)
	emit := func(event string, v any) {
		raw, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
		if fl != nil {
			fl.Flush()
		}
	}
	res, err := s.e.RunApprox(req, func(rr engine.RoundResult) {
		emit("round", rr)
	})
	if err != nil {
		emit("error", map[string]string{"error": err.Error()})
		return
	}
	emit("done", res)
}

func (s *Server) handleExact(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SQL string `json:"sql"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	res, err := s.e.RunExact(req.SQL)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, res)
}

func (s *Server) handleIngest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Rows int    `json:"rows"`
		Seed uint64 `json:"seed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.Rows <= 0 {
		req.Rows = 100_000
	}
	if req.Seed == 0 {
		req.Seed = 99
	}
	rows := MakeIngestRows(req.Rows, req.Seed)
	added, err := s.e.IngestSales(rows, req.Seed)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"ok": true, "added": added,
		"sales_rows": s.e.SalesRows(), "sales_sample": s.e.SalesSampleRows(),
	})
}

func (s *Server) handleStrata(w http.ResponseWriter, r *http.Request) {
	ss := s.e.SalesSampleStore()
	writeJSON(w, ss.StratumSizes())
}

func decodeRequest(w http.ResponseWriter, r *http.Request) (engine.ApproxRequest, bool) {
	var req engine.ApproxRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err.Error())
		return req, false
	}
	if req.SQL == "" {
		writeErr(w, 400, "sql is required")
		return req, false
	}
	if req.Confidence <= 0 {
		req.Confidence = 0.95
	}
	return req, true
}

// MakeIngestRows synthesizes new arriving sales rows (latest year) using the
// same skewed distributions as the generator; exported for the CLI too.
func MakeIngestRows(n int, seed uint64) []*engine.IngestRow {
	rng := stats.NewSplitMix64(seed)
	townW := engine.ZipfWeights(engine.NumTowns, 1.15)
	catW := engine.ZipfWeights(engine.NumCats, 0.9)
	prodW := engine.ZipfWeights(engine.NumProds, 1.05)
	supW := engine.ZipfWeights(engine.NumSuppl, 0.8)
	rows := make([]*engine.IngestRow, n)
	for i := range rows {
		year := engine.FirstYear + engine.NumYears - 1
		town := pick(rng, townW)
		if town >= engine.NumTowns-engine.SmallTowns && rng.Float64() > 0.02 {
			town = rng.Intn(engine.NumTowns - engine.SmallTowns)
		}
		cat := pick(rng, catW)
		prod := pick(rng, prodW)
		sup := pick(rng, supW)
		month := 1 + rng.Intn(12)
		qty := 1 + int(rng.Exp()*8)
		if rng.Float64() < 0.01 {
			qty += 50 + rng.Intn(450)
		}
		unit := (25 + float64(cat)*7 + rng.Exp()*12) * (0.92 + rng.Float64()*0.16)
		amount := float64(qty) * unit
		cost := amount * (0.72 + rng.Float64()*0.12)
		rows[i] = &engine.IngestRow{
			Year: int64(year), Town: int64(town), Cat: int64(cat), Prod: int64(prod),
			Supplier: int64(sup), Month: int64(month), Qty: int64(qty), Amount: amount, Cost: cost,
		}
	}
	return rows
}

func pick(rng *stats.SplitMix64, w []float64) int {
	u := rng.Float64()
	var cum float64
	for i, x := range w {
		cum += x
		if u < cum {
			return i
		}
	}
	return len(w) - 1
}
