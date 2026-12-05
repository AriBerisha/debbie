package setup

import (
	"context"
	"fmt"
	"slices"
	"time"

	"debbie/internal/agent"
	"debbie/internal/provider"
)

// ContextReport is what a provider's server says about the context of the
// model in use, for /context (SPEC §11.1).
type ContextReport struct {
	// PerRequest is the most one request may hold: llama-server's context
	// per slot, vLLM's max_model_len, the context window Claude's models
	// API gives. 0 when the server doesn't say.
	PerRequest int
	// Source says where PerRequest came from, for the user.
	Source string
	// Trained is the context the model was trained for (llama-server's
	// n_ctx_train); 0 when unknown.
	Trained int
	// Slots is how many requests llama-server serves at once; 0 unknown.
	Slots int
}

// ServerContext asks the provider's server how much context the model in
// use has. It loads no model: a llama-server router speaks only for a
// model it has loaded.
func (c *Conn) ServerContext(ctx context.Context) (ContextReport, error) {
	var r ContextReport
	switch a := c.Adapter.(type) {
	case *provider.Anthropic:
		dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		info, err := a.Describe(dctx, c.Provider.Model)
		if err != nil {
			return r, err
		}
		r.PerRequest, r.Source = info.ContextWindow, "Claude's models API"
		return r, nil
	case *provider.OpenAI:
		var firstErr error
		if preset, _ := FindPreset(c.Provider.Preset); c.Provider.Preset == "" || preset.Props {
			sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			info, err := a.ServerInfo(sctx)
			cancel()
			if err == nil && info.ContextWindow > 0 {
				r.PerRequest, r.Slots, r.Source = info.ContextWindow, info.Slots, "llama-server's /props"
			}
			firstErr = err
		}
		mctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		models, err := a.Models(mctx)
		cancel()
		for _, m := range models {
			if m.ID != c.Provider.Model {
				continue
			}
			r.Trained = m.Trained
			if r.PerRequest == 0 && m.ContextWindow > 0 {
				r.PerRequest, r.Source = m.ContextWindow, "the server's model list"
			}
		}
		if r.PerRequest > 0 || r.Trained > 0 || ctx.Err() != nil {
			return r, ctx.Err()
		}
		if err == nil {
			err = firstErr
		}
		return r, err
	}
	return r, fmt.Errorf("provider %s can't say how much context its model has", c.Name)
}

// contextSizes are the round sizes /context offers besides the server's.
var contextSizes = []int{8_192, 16_384, 32_768, 65_536, 131_072, 200_000, 262_144, 524_288, 1_000_000}

// RecommendedContext is the context size to suggest for a model: the most
// the server takes per request, which is the size the model has there;
// else the one set now; else the usual guess.
func RecommendedContext(r ContextReport, current int) int {
	switch {
	case r.PerRequest > 0:
		return r.PerRequest
	case current > 0:
		return current
	}
	return DefaultContextWindow
}

// ContextChoices are the sizes /context offers, smallest first: round
// sizes up to the most the server takes per request (all of them when it
// doesn't say), the server's own and the one set now.
func ContextChoices(r ContextReport, current int) []int {
	var sizes []int
	add := func(n int) {
		if n >= 1024 && !slices.Contains(sizes, n) {
			sizes = append(sizes, n)
		}
	}
	limit := r.PerRequest
	if limit == 0 {
		limit = r.Trained // more than that and the model is lost anyway
	}
	for _, n := range contextSizes {
		if limit == 0 || n <= limit {
			add(n)
		}
	}
	add(r.PerRequest)
	if r.PerRequest == 0 || r.Trained <= r.PerRequest {
		add(r.Trained) // more than the server takes would only fail
	}
	add(current)
	slices.Sort(sizes)
	return sizes
}

// RecommendedAutoCompact is when to compact a conversation with a context
// of window tokens: agent.RecommendedAutoCompact.
func RecommendedAutoCompact(window int) int { return agent.RecommendedAutoCompact(window) }
