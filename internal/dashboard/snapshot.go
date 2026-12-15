// The overview data: one snapshot of tiles, per-user spend, top requests
// and the spend chart, served as JSON (/dashboard/api/data) and pushed
// over SSE every 3 seconds (/dashboard/events). All days are UTC, the
// same days budgets use.

package dashboard

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"

	"github.com/Oluiy/ai-cost-guard/internal/cost"
	"github.com/Oluiy/ai-cost-guard/internal/logging"
)

// snapshot is the JSON sent by both /dashboard/api/data and the SSE feed.
type snapshot struct {
	GeneratedAt  string          `json:"generated_at"`
	Range        string          `json:"range"`
	User         string          `json:"user"`
	AllUsers     []string        `json:"all_users"`
	Provider     string          `json:"provider"`
	AllProviders []string        `json:"all_providers"`
	Today        todaySummary    `json:"today"`
	Users        []userRow       `json:"users"`
	Top          []requestRow    `json:"top"`
	Timeseries   []timeseriesRow `json:"timeseries"`
}

type todaySummary struct {
	TotalCostUSD float64 `json:"total_cost_usd"`
	Requests     int64   `json:"requests"`
	CacheHits    int64   `json:"cache_hits"`
	CacheHitRate float64 `json:"cache_hit_rate"`
	ActiveUsers  int     `json:"active_users"`
}

type userRow struct {
	UserID       string  `json:"user_id"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	Requests     int64   `json:"requests"`
	CacheHits    int64   `json:"cache_hits"`
}

type requestRow struct {
	Timestamp    string  `json:"timestamp"`
	UserID       string  `json:"user_id"`
	Model        string  `json:"model"`
	CostUSD      float64 `json:"cost_usd"`
	PromptTokens int     `json:"prompt_tokens"`
	CompTokens   int     `json:"completion_tokens"`
	LatencyMS    int64   `json:"latency_ms"`
	FinishReason string  `json:"finish_reason"`
	costDetail
}

type timeseriesRow struct {
	Hour     string  `json:"hour"`
	CostUSD  float64 `json:"cost_usd"`
	Requests int64   `json:"requests"`
}

// rangeWindow turns ?range= into a start time and chart bucket size.
// "today" starts at UTC midnight and uses hours; 7d and 30d count back
// from now and use days. Anything else means "today".
func rangeWindow(rng string) (since time.Time, granularity logging.Granularity, normalized string) {
	now := time.Now().UTC()
	switch rng {
	case "7d":
		return now.Add(-7 * 24 * time.Hour), logging.GranularityDay, "7d"
	case "30d":
		return now.Add(-30 * 24 * time.Hour), logging.GranularityDay, "30d"
	default:
		startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		return startOfDay, logging.GranularityHour, "today"
	}
}

const dateOnlyLayout = "2006-01-02"

// customDateRange parses ?from=&to= (YYYY-MM-DD, UTC). until is the last
// millisecond of `to`, not its midnight, so the end day is included. ok
// is false for a missing or bad date, or from after to.
func customDateRange(fromStr, toStr string) (since, until time.Time, ok bool) {
	from, err1 := time.ParseInLocation(dateOnlyLayout, fromStr, time.UTC)
	to, err2 := time.ParseInLocation(dateOnlyLayout, toStr, time.UTC)
	if err1 != nil || err2 != nil || to.Before(from) {
		return time.Time{}, time.Time{}, false
	}
	return from, to.Add(24*time.Hour - time.Millisecond), true
}

// modelsForProvider turns a provider name, such as "anthropic", into the
// logged model names that route to it, since rows have no provider
// column. It only looks at the last 30 days. When nothing matches it
// returns an empty list, which the queries treat as no filter at all.
func (h *Handler) modelsForProvider(ctx context.Context, provider string) ([]string, error) {
	if provider == "" {
		return nil, nil
	}
	allModels, err := h.Store.DistinctModels(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	if err != nil {
		return nil, err
	}
	var matched []string
	for _, m := range allModels {
		if p, ok := cost.ProviderFor(m); ok && p == provider {
			matched = append(matched, m)
		}
	}
	return matched, nil
}

// distinctProviders lists the providers seen in the last 30 days, for the
// filter dropdown.
func (h *Handler) distinctProviders(ctx context.Context) ([]string, error) {
	allModels, err := h.Store.DistinctModels(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, m := range allModels {
		if p, ok := cost.ProviderFor(m); ok {
			seen[p] = true
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func (h *Handler) buildSnapshot(ctx context.Context, rng, userFilter, providerFilter string) (snapshot, error) {
	since, granularity, normalizedRange := rangeWindow(rng)
	now := time.Now().UTC()

	providerModels, err := h.modelsForProvider(ctx, providerFilter)
	if err != nil {
		return snapshot{}, err
	}

	summaries, err := h.Store.SummarySince(ctx, since, userFilter, providerModels...)
	if err != nil {
		return snapshot{}, err
	}
	top, err := h.Store.TopExpensive(ctx, since, 10, userFilter, providerModels...)
	if err != nil {
		return snapshot{}, err
	}
	buckets, err := h.Store.TimeSeriesSince(ctx, since, granularity, userFilter, providerModels...)
	if err != nil {
		return snapshot{}, err
	}
	// A fixed, unfiltered window, so picking a range or user never removes
	// an option from its own dropdown.
	allUsers, err := h.Store.DistinctUsers(ctx, now.Add(-30*24*time.Hour))
	if err != nil {
		return snapshot{}, err
	}
	allProviders, err := h.distinctProviders(ctx)
	if err != nil {
		return snapshot{}, err
	}

	today := todaySummary{ActiveUsers: len(summaries)}
	users := make([]userRow, 0, len(summaries))
	for _, s := range summaries {
		today.TotalCostUSD += s.TotalCostUSD
		today.Requests += s.Requests
		today.CacheHits += s.CacheHits
		users = append(users, userRow{
			UserID: s.UserID, TotalCostUSD: s.TotalCostUSD, Requests: s.Requests, CacheHits: s.CacheHits,
		})
	}
	if today.Requests > 0 {
		today.CacheHitRate = float64(today.CacheHits) / float64(today.Requests)
	}

	topRows := make([]requestRow, 0, len(top))
	for _, r := range top {
		topRows = append(topRows, requestRow{
			Timestamp: r.Timestamp.Format(time.RFC3339), UserID: r.UserID, Model: r.Model,
			CostUSD: r.CostUSD, PromptTokens: r.PromptTokens, CompTokens: r.CompletionTokens,
			LatencyMS: r.LatencyMS, FinishReason: r.FinishReason, costDetail: detailOf(r),
		})
	}

	tsRows := make([]timeseriesRow, 0, len(buckets))
	for _, b := range buckets {
		tsRows = append(tsRows, timeseriesRow{
			Hour: b.Hour.Format(time.RFC3339), CostUSD: b.CostUSD, Requests: b.Requests,
		})
	}

	return snapshot{
		GeneratedAt:  now.Format(time.RFC3339),
		Range:        normalizedRange,
		User:         userFilter,
		AllUsers:     allUsers,
		Provider:     providerFilter,
		AllProviders: allProviders,
		Today:        today,
		Users:        users,
		Top:          topRows,
		Timeseries:   tsRows,
	}, nil
}

// Data serves one snapshot. Optional filters: ?range=today|7d|30d,
// ?user=<id>, ?provider=<name>.
func (h *Handler) Data(c *fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(c.Context(), snapshotQueryTimeout)
	defer cancel()
	snap, err := h.buildSnapshot(ctx, c.Query("range"), c.Query("user"), c.Query("provider"))
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}
	return c.JSON(snap)
}

// Events sends the same snapshot as Server-Sent Events every 3 seconds.
// Filters are fixed at connect time, so the page reconnects to change
// them. The loop ends only when a write to the client fails.
func (h *Handler) Events(c *fiber.Ctx) error {
	rng := c.Query("range")
	userFilter := c.Query("user")
	providerFilter := c.Query("provider")

	c.Set("Content-Type", "text/event-stream")
	c.Set("Cache-Control", "no-cache")
	c.Set("Connection", "keep-alive")

	c.Context().SetBodyStreamWriter(fasthttp.StreamWriter(func(w *bufio.Writer) {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			ctx, cancel := context.WithTimeout(context.Background(), snapshotQueryTimeout)
			snap, err := h.buildSnapshot(ctx, rng, userFilter, providerFilter)
			cancel()
			if err == nil {
				b, _ := json.Marshal(snap)
				fmt.Fprintf(w, "data: %s\n\n", b)
				if w.Flush() != nil {
					return
				}
			}
			<-ticker.C
		}
	}))
	return nil
}
