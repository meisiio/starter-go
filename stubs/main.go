package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func discrepancyCount() int {
	if raw := strings.TrimSpace(os.Getenv("DISCREPANCY_COUNT")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return 10
}

func main() {
	svc := strings.ToUpper(os.Getenv("STUB_SERVICE"))
	if svc == "" {
		svc = "S5"
	}
	port := os.Getenv("PORT")
	if port == "" {
		switch svc {
		case "S2":
			port = "8082"
		case "S3":
			port = "8083"
		default:
			port = "8085"
		}
	}
	discN := discrepancyCount()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "ok",
			"service": svc + "-STUB",
		})
	})

	switch svc {
	case "S2":
		mux.HandleFunc("GET /api/v1/journal-entries", func(w http.ResponseWriter, r *http.Request) {
			log.Printf("[S2-STUB] %s %s cid=%s", r.Method, r.URL.String(), r.Header.Get("X-Correlation-ID"))
			now := time.Now().UTC()
			today := now.Format("2006-01-02")
			items := make([]map[string]any, 0, discN+1)
			// One balanced/matched transfer
			items = append(items, map[string]any{
				"id":            "0192a7e9-0001-7000-8000-000000000000",
				"entry_number":  1000,
				"entry_type":    "TRANSFER_EXTERNAL",
				"reference_id":  "11111111-1111-4111-8111-111111111111",
				"total_amount":  10000000,
				"posted_at":     now.Format(time.RFC3339),
				"business_date": today,
				"lines": []map[string]any{
					{"line_no": 1, "account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "direction": "DEBIT", "amount": 10000000, "balance_after": 90000000},
				},
			})
			// discN external transfers that will yield exactly discN discrepancies vs S5
			for i := 1; i <= discN; i++ {
				amt := int64(1000000 * i)
				items = append(items, map[string]any{
					"id":            fmt.Sprintf("0192a7e9-0001-7000-8000-%012d", i),
					"entry_number":  1000 + i,
					"entry_type":    "TRANSFER_EXTERNAL",
					"reference_id":  fmt.Sprintf("10000000-0000-4000-8000-%012d", i),
					"total_amount":  amt,
					"posted_at":     now.Format(time.RFC3339),
					"business_date": today,
					"lines": []map[string]any{
						{"line_no": 1, "account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "direction": "DEBIT", "amount": amt, "balance_after": 50000000},
					},
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_cursor": nil})
		})
		// Single entry (used to verify the amount of a reversal approval). The seeded case entry
		// and the generated stub entries exist; anything else is 404.
		mux.HandleFunc("GET /api/v1/journal-entries/{id}", func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			var amt int64
			switch {
			case id == "0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11":
				amt = 25000000
			case strings.HasPrefix(id, "0192a7e9-0001-7000-8000-"):
				n, err := strconv.Atoi(strings.TrimPrefix(id, "0192a7e9-0001-7000-8000-"))
				if err != nil {
					http.NotFound(w, r)
					return
				}
				amt = int64(1000000 * n)
				if n == 0 {
					amt = 10000000
				}
			default:
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"title": "Resource not found", "status": 404, "code": "NOT_FOUND"})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": id, "entry_type": "TRANSFER_EXTERNAL", "total_amount": amt,
				"lines": []map[string]any{
					{"line_no": 1, "account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "direction": "DEBIT", "amount": amt},
					{"line_no": 2, "account_id": "b1ffcd00-0d1c-4fe9-cc7e-7cc0ce491b22", "direction": "CREDIT", "amount": amt},
				},
			})
		})
		mux.HandleFunc("GET /api/v1/reports/trial-balance", func(w http.ResponseWriter, r *http.Request) {
			log.Printf("[S2-STUB] %s %s cid=%s", r.Method, r.URL.String(), r.Header.Get("X-Correlation-ID"))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"as_of_date":   time.Now().UTC().Format("2006-01-02"),
				"total_debit":  35000000,
				"total_credit": 35000000,
				"is_balanced":  true,
				"accounts":     []any{},
			})
		})

	case "S3":
		mux.HandleFunc("GET /api/v1/transfers", func(w http.ResponseWriter, r *http.Request) {
			log.Printf("[S3-STUB] %s %s cid=%s", r.Method, r.URL.String(), r.Header.Get("X-Correlation-ID"))
			now := time.Now().UTC().Format(time.RFC3339)
			items := make([]map[string]any, 0, discN+1)
			items = append(items, map[string]any{
				"id":                "11111111-1111-4111-8111-111111111111",
				"source_account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
				"amount":            map[string]any{"amount": 10000000, "currency": "IRR"},
				"type":              "EXTERNAL",
				"status":            "COMPLETED",
				"created_at":        now,
			})
			for i := 1; i <= discN; i++ {
				amt := int64(1000000 * i)
				items = append(items, map[string]any{
					"id":                fmt.Sprintf("10000000-0000-4000-8000-%012d", i),
					"source_account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
					"amount":            map[string]any{"amount": amt, "currency": "IRR"},
					"type":              "EXTERNAL",
					"status":            "COMPLETED",
					"created_at":        now,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_cursor": nil})
		})

	case "S5":
		mux.HandleFunc("GET /api/v1/settlement-reports", func(w http.ResponseWriter, r *http.Request) {
			log.Printf("[S5-STUB] %s %s cid=%s", r.Method, r.URL.String(), r.Header.Get("X-Correlation-ID"))
			date := r.URL.Query().Get("date")
			if date == "" {
				date = time.Now().UTC().Format("2006-01-02")
			}
			now := time.Now().UTC().Format(time.RFC3339)
			txs := make([]map[string]any, 0, discN/2+1)
			// Matching transaction
			txs = append(txs, map[string]any{
				"transaction_reference": "TX-STL-0000",
				"transfer_id":           "11111111-1111-4111-8111-111111111111",
				"account_id":            "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
				"amount":                map[string]any{"amount": 10000000, "currency": "IRR"},
				"source_bank":           "099",
				"destination_bank":      "012",
				"channel":               "PAYA",
				"status":                "SETTLED",
				"settled_at":            now,
			})
			// First half: amount mismatch (-100,000 IRR). Second half: omitted -> MISSING_IN_SETTLEMENT.
			var total int64 = 10000000
			for i := 1; i <= discN/2; i++ {
				amt := int64(1000000*i) - 100000
				total += amt
				txs = append(txs, map[string]any{
					"transaction_reference": fmt.Sprintf("TX-STL-%04d", i),
					"transfer_id":           fmt.Sprintf("10000000-0000-4000-8000-%012d", i),
					"account_id":            "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
					"amount":                map[string]any{"amount": amt, "currency": "IRR"},
					"source_bank":           "099",
					"destination_bank":      "012",
					"channel":               "PAYA",
					"status":                "SETTLED",
					"settled_at":            now,
				})
			}
			resp := map[string]any{
				"report_id":     "0192a7e9-5555-7000-8000-000000000005",
				"business_date": date,
				"total_records": len(txs),
				"total_amount":  map[string]any{"amount": total, "currency": "IRR"},
				"generated_at":  now,
				"transactions":  txs,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		})
	}

	addr := fmt.Sprintf("0.0.0.0:%s", port)
	log.Printf("[%s-STUB] listening on %s (discrepancies=%d)", svc, addr, discN)
	log.Fatal(http.ListenAndServe(addr, mux))
}
