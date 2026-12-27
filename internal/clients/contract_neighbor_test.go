package clients

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// Live neighbor contract tests.
// Run with: NEIGHBOR_BASE_URL=http://<neighbor>:8082 S6_TO_S2_SERVICE_TOKEN=<token> go test -run TestContractNeighbor -v ./internal/clients
func neighborURL(t *testing.T) string {
	t.Helper()
	base := strings.TrimRight(os.Getenv("NEIGHBOR_BASE_URL"), "/")
	if base == "" {
		t.Skip("NEIGHBOR_BASE_URL is not set: skipping live contract test against the neighbor")
	}
	return base
}

func stamp() string { return time.Now().UTC().Format(time.RFC3339) }

func TestContractNeighborJournalEntriesSuccess(t *testing.T) {
	base := neighborURL(t)
	token := strings.TrimSpace(os.Getenv("S6_TO_S2_SERVICE_TOKEN"))
	t.Logf("[%s] GET %s/api/v1/journal-entries?limit=1", stamp(), base)

	client := NewS2Client(S2ClientConfig{BaseURL: base, Timeout: 5 * time.Second, ReadToken: token})
	page, err := client.FetchJournalEntries(context.Background(), JournalEntryQuery{Limit: 1})
	t.Logf("[%s] finished, error=%v", stamp(), err)
	if err != nil {
		t.Fatalf("the neighbor broke the contract or is unreachable: %v", err)
	}
	if page == nil || len(page.Items) > 1 {
		t.Errorf("limit=1 must return at most one item, got %+v", page)
	}
}

func TestContractNeighborErrorIsProblemDetails(t *testing.T) {
	base := neighborURL(t)
	target := base + "/api/v1/journal-entries?from=not-a-date"
	t.Logf("[%s] GET %s", stamp(), target)

	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token := strings.TrimSpace(os.Getenv("S6_TO_S2_SERVICE_TOKEN")); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("neighbor unreachable: %v", err)
	}
	defer resp.Body.Close()
	t.Logf("[%s] status=%d content-type=%q", stamp(), resp.StatusCode, resp.Header.Get("Content-Type"))

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("Content-Type = %q, want application/problem+json", ct)
	}
	var p map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	for _, field := range []string{"title", "status", "code"} {
		if _, ok := p[field]; !ok {
			t.Errorf("problem body lacks %q: %v", field, p)
		}
	}
}
