package web_search

import (
	"context"
	"fmt"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
)

// startMeteredSearch registers one usage event for a single paid vendor search
// request. A registration failure returns an error and the caller must not
// issue the paid request. Retries and page fetches each start their own event.
func startMeteredSearch(ctx context.Context, provider string, request types.WebSearchRequest) (*usage.Call, error) {
	call, err := usage.Start(ctx, usage.Request{
		ModelName: provider,
		Service:   "web_search",
		Metrics: types.JSONMap{
			"queries":     1,
			"max_results": request.MaxResults,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("register web search usage: %w", err)
	}
	return call, nil
}

// startMeteredFetch registers one usage event for a single paid vendor page
// fetch (a search follow-up that some providers bill separately).
func startMeteredFetch(ctx context.Context, provider string) (*usage.Call, error) {
	call, err := usage.Start(ctx, usage.Request{
		ModelName: provider,
		Service:   "web_fetch",
		Metrics:   types.JSONMap{"pages": 1},
	})
	if err != nil {
		return nil, fmt.Errorf("register web fetch usage: %w", err)
	}
	return call, nil
}
