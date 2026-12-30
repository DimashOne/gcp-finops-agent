package pricing

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// toServer sends requests for the real API to a test server.
func toServer(srv *httptest.Server) http.RoundTripper {
	return roundTrip(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = "http", srv.Listener.Addr().String()
		return http.DefaultTransport.RoundTrip(r)
	})
}

func TestRedirectsDoNotGetTheKey(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Redirect(w, r, "https://evil.example/", http.StatusFound)
	}))
	defer srv.Close()
	c := &Client{APIKey: "k", Transport: toServer(srv)}
	if err := c.getJSON(context.Background(), baseURL+"/services", &struct{}{}); err == nil || calls != 1 {
		t.Errorf("a redirect must be an error after one call, got %v after %d", err, calls)
	}
}

func TestQuerySKUsParsesUnitsAndNanosAndFilters(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/services":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"services": []map[string]any{
					{"serviceId": "6F81-5844-456A", "displayName": "Compute Engine"},
					{"serviceId": "24E6-581D-38E5", "displayName": "BigQuery"},
				},
			})
		case "/v1/services/6F81-5844-456A/skus":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skus": []map[string]any{
					{
						"skuId":          "SKU-N2-CORE-US",
						"description":    "N2 Instance Core running in Americas",
						"serviceRegions": []string{"us-central1", "us-east1"},
						"category": map[string]any{
							"resourceFamily": "Compute",
							"resourceGroup":  "N2Standard",
							"usageType":      "OnDemand",
						},
						"pricingInfo": []map[string]any{
							{
								"effectiveTime": "2026-12-01T00:00:00Z",
								"pricingExpression": map[string]any{
									"usageUnit":            "h",
									"usageUnitDescription": "hour",
									"displayQuantity":      1,
									"tieredRates": []map[string]any{
										{
											"startUsageAmount": 0,
											"unitPrice": map[string]any{
												"currencyCode": "USD",
												"units":        "0",
												"nanos":        31611000,
											},
										},
									},
								},
							},
						},
					},
					{
						"skuId":          "SKU-N2-CORE-EU",
						"description":    "N2 Instance Core running in Europe",
						"serviceRegions": []string{"europe-west1"},
						"category": map[string]any{
							"resourceFamily": "Compute",
							"resourceGroup":  "N2Standard",
							"usageType":      "Spot",
						},
						"pricingInfo": []map[string]any{},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &Client{Transport: toServer(srv)}

	res, err := client.QuerySKUs(context.Background(), QueryInput{
		ServiceQuery: "Compute Engine",
		Keyword:      "N2 Instance Core",
		Region:       "us-central1",
		UsageType:    "OnDemand",
	})
	if err != nil {
		t.Fatalf("QuerySKUs failed: %v", err)
	}
	if res.MatchedCount != 1 {
		t.Fatalf("got %d SKUs, want 1", res.MatchedCount)
	}
	got := res.SKUs[0]
	if got.SKUId != "SKU-N2-CORE-US" {
		t.Fatalf("got sku %s, want SKU-N2-CORE-US", got.SKUId)
	}
	if math.Abs(got.UnitPrice-0.031611) > 1e-6 {
		t.Fatalf("got price %f, want 0.031611", got.UnitPrice)
	}
	if res.PriceType != "list_price" {
		t.Fatalf("got price_type %q, want list_price", res.PriceType)
	}
}

func TestCredentialsAreUsedOnlyWithoutAnAPIKey(t *testing.T) {
	var auth, key string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, key = r.Header.Get("Authorization"), r.Header.Get("X-Goog-Api-Key")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &Client{Transport: toServer(srv), Token: func(context.Context) (string, error) { return "t", nil }}
	for _, tc := range []struct{ apiKey, wantAuth string }{{"", "Bearer t"}, {"k", ""}} {
		c.APIKey = tc.apiKey
		if err := c.getJSON(context.Background(), baseURL, &struct{}{}); err != nil {
			t.Fatal(err)
		}
		if auth != tc.wantAuth || key != tc.apiKey {
			t.Errorf("key %q: Authorization %q, key %q", tc.apiKey, auth, key)
		}
	}
}

func TestWholePriceListIsReadOnce(t *testing.T) {
	skuCalls, serviceCalls := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/services" {
			serviceCalls++
			_, _ = w.Write([]byte(`{"services":[{"serviceId":"S","displayName":"Compute Engine"}]}`))
			return
		}
		skuCalls++
		if r.URL.Query().Get("pageToken") == "" {
			_, _ = w.Write([]byte(`{"skus":[{"skuId":"a","description":"E2 Instance Core"},{"skuId":"b","description":"N2 Custom Core"}],"nextPageToken":"2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"skus":[{"skuId":"c","description":"N2 Instance Core"}]}`))
	}))
	defer srv.Close()
	c := &Client{Transport: toServer(srv)}
	for keyword, want := range map[string]int{"core n2": 2, "N2 Instance Core": 1, "z9": 0} {
		res, err := c.QuerySKUs(context.Background(), QueryInput{ServiceQuery: "Compute Engine", Keyword: keyword, Limit: 1})
		if err != nil || res.MatchedCount != want || res.Complete != (want < 2) || len(res.SKUs) > 1 {
			t.Errorf("%q: got %+v, %v", keyword, res, err)
		}
	}
	if skuCalls != 2 || serviceCalls != 1 {
		t.Errorf("%d calls for two price pages and %d for the services, want 2 and 1", skuCalls, serviceCalls)
	}
}

func TestLoadingAPriceListDoesNotBlockCachedOnes(t *testing.T) {
	loading, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/services/slow/skus" {
			close(loading) // a second read of the same list would panic here
			<-release
		}
		_, _ = w.Write([]byte(`{"skus":[{"skuId":"a"}]}`))
	}))
	defer srv.Close()
	c := &Client{Transport: toServer(srv)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := c.serviceSKUs(ctx, "cached", "USD"); err != nil {
		t.Fatal(err)
	}

	slow := make(chan error, 2)
	for range 2 {
		go func() {
			_, _, err := c.serviceSKUs(ctx, "slow", "USD")
			slow <- err
		}()
	}
	<-loading
	cached := make(chan error, 1)
	go func() {
		_, _, err := c.serviceSKUs(ctx, "cached", "USD")
		cached <- err
	}()
	select {
	case err := <-cached:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a cached list waited for another list to load")
	}
	close(release)
	for range 2 {
		if err := <-slow; err != nil {
			t.Error(err)
		}
	}
}
