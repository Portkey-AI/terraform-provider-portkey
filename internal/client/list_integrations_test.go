package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// pagedServer serves /integrations in pages of the requested size.
//   - total < 0 means the server never reports a total.
//   - ignorePage makes it answer every request with page 0.
//   - endless makes every page full and distinct, forever.
type pagedServer struct {
	total      int
	omitTotal  bool
	ignorePage bool
	endless    bool
}

func (p pagedServer) start(t *testing.T) (*Client, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		cur, _ := strconv.Atoi(r.URL.Query().Get("current_page"))
		if p.ignorePage {
			cur = 0
		}
		var items []string
		for i := cur * size; (p.endless || i < p.total) && i < (cur+1)*size; i++ {
			items = append(items, fmt.Sprintf(`{"id":"i%d","slug":"s%d"}`, i, i))
		}
		totalField := ""
		if !p.omitTotal {
			totalField = fmt.Sprintf(`"total":%d,`, p.total)
		}
		_, _ = fmt.Fprintf(w, `{"object":"list",%s"data":[%s]}`, totalField, strings.Join(items, ","))
	}))
	t.Cleanup(srv.Close)
	return newTestClient(t, srv.URL), &requests
}

// Each stop condition in ListIntegrations is checked on its own, because the
// 243-item case happens to satisfy both at once.
func TestListIntegrations_StopConditions(t *testing.T) {
	cases := []struct {
		name         string
		server       pagedServer
		wantItems    int
		wantRequests int32
	}{
		// 200 is an exact multiple of the page size: stopping on the reported
		// total takes 2 requests; relying on a short page would need a third.
		{"exact multiple, total reported", pagedServer{total: 200}, 200, 2},
		// No total: the short last page ends it.
		{"no total, partial last page", pagedServer{total: 243, omitTotal: true}, 243, 3},
		// No total and an exact multiple: only an empty page can end it.
		{"no total, exact multiple", pagedServer{total: 200, omitTotal: true}, 200, 3},
		{"empty", pagedServer{total: 0}, 0, 1},
		{"single short page", pagedServer{total: 7}, 7, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, requests := tc.server.start(t)
			got, err := c.ListIntegrations(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.wantItems || requests.Load() != tc.wantRequests {
				t.Errorf("got %d items in %d requests, want %d in %d", len(got), requests.Load(), tc.wantItems, tc.wantRequests)
			}
			// Pages are joined in order, with nothing repeated or skipped.
			for i, in := range got {
				if want := fmt.Sprintf("i%d", i); in.ID != want {
					t.Fatalf("item %d is %s, want %s", i, in.ID, want)
				}
			}
		})
	}
}

func TestListIntegrations_ServerThatIgnoresPagingIsAnErrorNotDuplicates(t *testing.T) {
	c, requests := pagedServer{total: 500, omitTotal: true, ignorePage: true}.start(t)
	got, err := c.ListIntegrations(context.Background())
	if err == nil || got != nil {
		t.Fatalf("want an error and no items, got %d items and err=%v", len(got), err)
	}
	if !strings.Contains(err.Error(), "same page twice") || requests.Load() > 3 {
		t.Errorf("should give up after the repeat (%d requests): %v", requests.Load(), err)
	}
}

func TestListIntegrations_NeverEndingListIsAnError(t *testing.T) {
	c, requests := pagedServer{endless: true, omitTotal: true}.start(t)
	got, err := c.ListIntegrations(context.Background())
	if err == nil || got != nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("want a 'did not finish' error and no items, got %d items and err=%v", len(got), err)
	}
	if requests.Load() != 1000 {
		t.Errorf("requests = %d, want the 1000-page limit", requests.Load())
	}
}

func TestListIntegrations_RequestErrorIsReturned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	defer srv.Close()
	if got, err := newTestClient(t, srv.URL).ListIntegrations(context.Background()); err == nil || got != nil {
		t.Errorf("want an error, got %v / %v", got, err)
	}
}
