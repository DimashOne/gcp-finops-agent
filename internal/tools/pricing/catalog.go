package pricing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"gcp-finops-agent/internal/policy"
	"gcp-finops-agent/internal/tools/bigquery"
)

// scope is enough to read the public price list, and nothing else in Cloud Billing can be changed with it.
const scope = "https://www.googleapis.com/auth/cloud-billing.readonly"

const baseURL = "https://cloudbilling.googleapis.com/v1"

type Client struct {
	APIKey string
	Token  bigquery.TokenSource // used when there is no API key
	// Transport is replaced in tests. The URL policy applies to every transport.
	Transport http.RoundTripper

	loading sync.Mutex // one price list is read at a time, to bound memory

	mu           sync.Mutex // guards the fields below; not held during requests
	lists        map[string]priceList
	services     []Service
	servicesRead time.Time
}

const (
	listTTL  = time.Hour
	maxLists = 6
	maxPages = 30 // Compute Engine, the longest list, has 7
)

type priceList struct {
	skus  []SKUPrice
	pages int
	read  time.Time
}

func NewClient(apiKey string) *Client {
	return &Client{APIKey: strings.TrimSpace(apiKey), Token: bigquery.ADC(scope)}
}

type Service struct {
	Name               string `json:"name"`
	ServiceID          string `json:"serviceId"`
	DisplayName        string `json:"displayName"`
	BusinessEntityName string `json:"businessEntityName,omitempty"`
}

type SKUPrice struct {
	SKUId           string   `json:"sku_id"`
	Description     string   `json:"description"`
	ServiceFamily   string   `json:"service_family"`
	ResourceGroup   string   `json:"resource_group"`
	UsageType       string   `json:"usage_type"`
	Regions         []string `json:"regions"`
	UsageUnit       string   `json:"usage_unit"`
	UnitDescription string   `json:"unit_description"`
	DisplayQuantity float64  `json:"display_quantity"`
	Currency        string   `json:"currency"`
	UnitPrice       float64  `json:"unit_price"`
	TierCount       int      `json:"tier_count"`
	EffectiveTime   string   `json:"effective_time,omitempty"`
}

type QueryInput struct {
	ServiceQuery string `json:"service_query" jsonschema:"Service name or ID to look up, e.g. 'Compute Engine', 'BigQuery', 'Cloud SQL', 'Cloud Storage', 'Vertex AI', or '6F81-5844-456A'"`
	Keyword      string `json:"keyword,omitempty" jsonschema:"Optional words that the SKU description must contain, in any order and case, e.g. 'N2 Instance Core', 'N2 Instance Ram', 'Commitment N2 Cpu', 'L4', 'Nearline'"`
	Region       string `json:"region,omitempty" jsonschema:"Optional GCP region filter, e.g. 'us-central1', 'europe-west1', 'global'"`
	UsageType    string `json:"usage_type,omitempty" jsonschema:"Optional usage type filter: OnDemand, Preemptible, Commit1Yr, Commit3Yr"`
	Currency     string `json:"currency,omitempty" jsonschema:"ISO-4217 currency code (default USD)"`
	Limit        int    `json:"limit,omitempty" jsonschema:"Maximum SKUs to return (default 20, max 50)"`
}

type QueryResult struct {
	Source         string     `json:"source"`
	PriceType      string     `json:"price_type"`
	RetrievedAtUTC string     `json:"retrieved_at_utc"`
	Service        *Service   `json:"service,omitempty"`
	MatchedCount   int        `json:"matched_count"`
	PagesRead      int        `json:"pages_read"`
	Complete       bool       `json:"complete"`
	SKUs           []SKUPrice `json:"skus"`
	Note           string     `json:"note,omitempty"`
}

func (c *Client) QuerySKUs(ctx context.Context, in QueryInput) (*QueryResult, error) {
	if strings.TrimSpace(in.ServiceQuery) == "" {
		return nil, fmt.Errorf("service_query is required")
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}

	svc, err := c.findService(ctx, in.ServiceQuery)
	if err != nil {
		return nil, err
	}

	skus, pagesRead, err := c.serviceSKUs(ctx, svc.ServiceID, currency)
	if err != nil {
		return nil, err
	}

	words := strings.Fields(strings.ToLower(in.Keyword))
	reg := strings.TrimSpace(in.Region)
	ut := strings.TrimSpace(in.UsageType)
	matched, total := []SKUPrice{}, 0
	for _, sku := range skus {
		if !containsAll(strings.ToLower(sku.Description), words) ||
			ut != "" && !strings.EqualFold(sku.UsageType, ut) ||
			reg != "" && !slices.ContainsFunc(sku.Regions, func(r string) bool { return strings.EqualFold(r, reg) }) {
			continue
		}
		total++
		if len(matched) < limit {
			matched = append(matched, sku)
		}
	}

	note := ""
	if total == 0 {
		note = "No SKU matches; this is not a zero price. Use fewer keywords, or check the region and service name."
	} else if total > len(matched) {
		note = "More SKUs match than are listed. Add keywords, a region, or a usage type."
	}

	return &QueryResult{
		Source:         "Google Cloud Billing Catalog API (v1)",
		PriceType:      "list_price",
		RetrievedAtUTC: time.Now().UTC().Format(time.RFC3339),
		Service:        svc,
		MatchedCount:   total,
		PagesRead:      pagesRead,
		Complete:       total == len(matched),
		SKUs:           matched,
		Note:           note,
	}, nil
}

// serviceSKUs reads the whole price list of a service, because SKUs come in no useful order: common
// machine types can be on the last pages. The list is kept for an hour.
func (c *Client) serviceSKUs(ctx context.Context, serviceID, currency string) ([]SKUPrice, int, error) {
	key := serviceID + "/" + currency
	if hit, ok := c.cachedList(key); ok {
		return hit.skus, hit.pages, nil
	}
	c.loading.Lock()
	defer c.loading.Unlock()
	if hit, ok := c.cachedList(key); ok { // another query read it meanwhile
		return hit.skus, hit.pages, nil
	}
	list := priceList{read: time.Now()}
	for pageToken := ""; ; {
		if list.pages == maxPages {
			return nil, 0, fmt.Errorf("the price list of service %s has more than %d pages", serviceID, maxPages)
		}
		params := url.Values{"currencyCode": {currency}, "pageSize": {"5000"}}
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		var resp skuListResponse
		endpoint := fmt.Sprintf("%s/services/%s/skus?%s", baseURL, url.PathEscape(serviceID), params.Encode())
		if err := c.getJSON(ctx, endpoint, &resp); err != nil {
			return nil, 0, err
		}
		list.pages++
		for _, raw := range resp.SKUs {
			list.skus = append(list.skus, raw.toSKUPrice(currency))
		}
		if pageToken = resp.NextPageToken; pageToken == "" {
			break
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lists == nil {
		c.lists = map[string]priceList{}
	}
	for len(c.lists) >= maxLists {
		oldest := ""
		for k, l := range c.lists {
			if oldest == "" || l.read.Before(c.lists[oldest].read) {
				oldest = k
			}
		}
		delete(c.lists, oldest)
	}
	c.lists[key] = list
	return list.skus, list.pages, nil
}

func (c *Client) cachedList(key string) (priceList, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	hit, ok := c.lists[key]
	return hit, ok && time.Since(hit.read) < listTTL
}

func containsAll(text string, words []string) bool {
	for _, w := range words {
		if !strings.Contains(text, w) {
			return false
		}
	}
	return true
}

func (c *Client) findService(ctx context.Context, query string) (*Service, error) {
	services, err := c.allServices(ctx)
	if err != nil {
		return nil, err
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var partial *Service
	for _, s := range services {
		if strings.EqualFold(s.ServiceID, q) || strings.EqualFold(s.DisplayName, q) {
			return &s, nil
		}
		if partial == nil && strings.Contains(strings.ToLower(s.DisplayName), q) {
			partial = &s
		}
	}
	if partial == nil {
		return nil, fmt.Errorf("no GCP Billing Catalog service matched %q", query)
	}
	return partial, nil
}

// allServices reads the names and IDs of all services, and keeps them as long as a price list.
func (c *Client) allServices(ctx context.Context) ([]Service, error) {
	c.mu.Lock()
	services, read := c.services, c.servicesRead
	c.mu.Unlock()
	if time.Since(read) < listTTL {
		return services, nil
	}
	services, read = nil, time.Now()
	pageToken := ""
	for range 5 {
		params := url.Values{"pageSize": {"5000"}}
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		var resp serviceListResponse
		if err := c.getJSON(ctx, baseURL+"/services?"+params.Encode(), &resp); err != nil {
			return nil, err
		}
		services = append(services, resp.Services...)
		if pageToken = resp.NextPageToken; pageToken == "" {
			break
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.services, c.servicesRead = services, read
	return services, nil
}

func (c *Client) getJSON(ctx context.Context, endpoint string, out any) error {
	if _, err := policy.ValidateReadRequest(http.MethodGet, endpoint); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if c.APIKey != "" {
		req.Header.Set("X-Goog-Api-Key", c.APIKey) // not in the URL, which appears in network errors
	} else if c.Token != nil {
		token, err := c.Token(ctx)
		if err != nil {
			return fmt.Errorf("no access to the price list: set GCP_BILLING_API_KEY or sign in with Application Default Credentials: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}

	hc := &http.Client{
		Transport: c.Transport,
		Timeout:   25 * time.Second,
		// A redirect would take the key to another host, so it is an error.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("billing catalog request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return fmt.Errorf("read billing catalog response: %w", err)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("Cloud Billing Catalog API returned HTTP %d: enable the Cloud Billing API in the project of the API key (GCP_BILLING_API_KEY) or of the Application Default Credentials", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Cloud Billing Catalog API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode billing catalog JSON: %w", err)
	}
	return nil
}

type serviceListResponse struct {
	Services      []Service `json:"services"`
	NextPageToken string    `json:"nextPageToken"`
}

type skuListResponse struct {
	SKUs          []rawSKU `json:"skus"`
	NextPageToken string   `json:"nextPageToken"`
}

type rawSKU struct {
	SKUId          string   `json:"skuId"`
	Description    string   `json:"description"`
	ServiceRegions []string `json:"serviceRegions"`
	Category       struct {
		ResourceFamily string `json:"resourceFamily"`
		ResourceGroup  string `json:"resourceGroup"`
		UsageType      string `json:"usageType"`
	} `json:"category"`
	PricingInfo []struct {
		EffectiveTime     string `json:"effectiveTime"`
		PricingExpression struct {
			UsageUnit            string  `json:"usageUnit"`
			UsageUnitDescription string  `json:"usageUnitDescription"`
			DisplayQuantity      float64 `json:"displayQuantity"`
			TieredRates          []struct {
				UnitPrice struct {
					CurrencyCode string `json:"currencyCode"`
					Units        string `json:"units"`
					Nanos        int64  `json:"nanos"`
				} `json:"unitPrice"`
			} `json:"tieredRates"`
		} `json:"pricingExpression"`
	} `json:"pricingInfo"`
}

func (r rawSKU) toSKUPrice(fallbackCurrency string) SKUPrice {
	out := SKUPrice{
		SKUId:         r.SKUId,
		Description:   r.Description,
		ServiceFamily: r.Category.ResourceFamily,
		ResourceGroup: r.Category.ResourceGroup,
		UsageType:     r.Category.UsageType,
		Regions:       r.ServiceRegions,
		Currency:      fallbackCurrency,
	}
	if len(r.PricingInfo) == 0 {
		return out
	}
	pi := r.PricingInfo[0]
	out.EffectiveTime = pi.EffectiveTime
	out.UsageUnit = pi.PricingExpression.UsageUnit
	out.UnitDescription = pi.PricingExpression.UsageUnitDescription
	out.DisplayQuantity = pi.PricingExpression.DisplayQuantity
	out.TierCount = len(pi.PricingExpression.TieredRates)

	// Pick the first non-zero tiered rate (or tier 0 if all free).
	for _, tier := range pi.PricingExpression.TieredRates {
		var units int64
		if tier.UnitPrice.Units != "" {
			_, _ = fmt.Sscan(tier.UnitPrice.Units, &units)
		}
		price := float64(units) + float64(tier.UnitPrice.Nanos)/1e9
		if tier.UnitPrice.CurrencyCode != "" {
			out.Currency = tier.UnitPrice.CurrencyCode
		}
		out.UnitPrice = price
		if price > 0 {
			break
		}
	}
	return out
}
