package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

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
			resp := map[string]any{
				"items": []map[string]any{
					{
						"id":            "0192a7e9-0001-7000-8000-000000000001",
						"entry_number":  1001,
						"entry_type":    "TRANSFER_EXTERNAL",
						"reference_id":  "11111111-1111-4111-8111-111111111111",
						"total_amount":  10000000,
						"posted_at":     now.Format(time.RFC3339),
						"business_date": today,
						"lines": []map[string]any{
							{"line_no": 1, "account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "direction": "DEBIT", "amount": 10000000, "balance_after": 90000000},
						},
					},
					{
						"id":            "0192a7e9-0002-7000-8000-000000000002",
						"entry_number":  1002,
						"entry_type":    "TRANSFER_EXTERNAL",
						"reference_id":  "22222222-2222-4222-8222-222222222222",
						"total_amount":  25000000,
						"posted_at":     now.Format(time.RFC3339),
						"business_date": today,
						"lines": []map[string]any{
							{"line_no": 1, "account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "direction": "DEBIT", "amount": 25000000, "balance_after": 65000000},
						},
					},
				},
				"next_cursor": nil,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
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
			resp := map[string]any{
				"items": []map[string]any{
					{
						"id":                "11111111-1111-4111-8111-111111111111",
						"source_account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
						"amount":            map[string]any{"amount": 10000000, "currency": "IRR"},
						"type":              "EXTERNAL",
						"status":            "COMPLETED",
						"created_at":        now,
					},
					{
						"id":                "22222222-2222-4222-8222-222222222222",
						"source_account_id": "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
						"amount":            map[string]any{"amount": 25000000, "currency": "IRR"},
						"type":              "EXTERNAL",
						"status":            "COMPLETED",
						"created_at":        now,
					},
				},
				"next_cursor": nil,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		})

	case "S5":
		mux.HandleFunc("GET /api/v1/settlement-reports", func(w http.ResponseWriter, r *http.Request) {
			log.Printf("[S5-STUB] %s %s cid=%s", r.Method, r.URL.String(), r.Header.Get("X-Correlation-ID"))
			date := r.URL.Query().Get("date")
			if date == "" {
				date = time.Now().UTC().Format("2006-01-02")
			}
			now := time.Now().UTC().Format(time.RFC3339)
			// Matches openapi/settlement.yaml; second tx intentionally differs by 500,000 IRR
			// so S6 detects an AMOUNT_MISMATCH discrepancy and publishes reconciliation.ExceptionOpened.
			resp := map[string]any{
				"report_id":     "0192a7e9-5555-7000-8000-000000000005",
				"business_date": date,
				"total_records": 2,
				"total_amount":  map[string]any{"amount": 34500000, "currency": "IRR"},
				"generated_at":  now,
				"transactions": []map[string]any{
					{
						"transaction_reference": "TX-STL-0001",
						"transfer_id":           "11111111-1111-4111-8111-111111111111",
						"account_id":            "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
						"amount":                map[string]any{"amount": 10000000, "currency": "IRR"},
						"source_bank":           "099",
						"destination_bank":      "012",
						"channel":               "PAYA",
						"status":                "SETTLED",
						"settled_at":            now,
					},
					{
						"transaction_reference": "TX-STL-0002",
						"transfer_id":           "22222222-2222-4222-8222-222222222222",
						"account_id":            "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
						"amount":                map[string]any{"amount": 24500000, "currency": "IRR"},
						"source_bank":           "099",
						"destination_bank":      "012",
						"channel":               "PAYA",
						"status":                "SETTLED",
						"settled_at":            now,
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		})
	}

	addr := fmt.Sprintf("0.0.0.0:%s", port)
	log.Printf("[%s-STUB] listening on %s", svc, addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}
