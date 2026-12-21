package setup

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"debbie/internal/agent"
	"debbie/internal/config"
	"debbie/internal/effort"
	"debbie/internal/prompt"
	"debbie/internal/provider"
)

// cloudParallel is how many agents run at once on a cloud provider, which
// takes many requests side by side, unless the config allows more. A server
// of the user's has as many parallel slots as it was started with, each with
// its share of the context, so there subagents.max_parallel decides.
const cloudParallel = 4

// Workers works out what the task tool's agents run on, from the config's
// subagents section as it is now: a provider and model of their own, such
// as a local server under a Claude lead, or else the conversation's.
type Workers struct {
	config func() config.Config // as it is now; asked from the agents' goroutines
	getenv func(string) string
	secret func(...string)
	active func() *Conn // the provider of the conversation

	mu   sync.Mutex
	conn *Conn           // the connection of the agents' own provider
	made config.Provider // what it was made from, without the context sizes
}

// NewWorkers returns what works out the agents' provider from the config
// that cfg returns (Manager.Snapshot). secret learns the API keys it
// connects with, to keep them out of all output.
func NewWorkers(cfg func() config.Config, getenv func(string) string, secret func(...string), active func() *Conn) *Workers {
	return &Workers{config: cfg, getenv: getenv, secret: secret, active: active}
}

// Current says what agents run on now, connecting to their provider the
// first time it is needed.
func (w *Workers) Current() (agent.Workers, error) {
	return w.CurrentContext(context.Background())
}

// CurrentContext lets a conversation cancel an in-progress connection to
// the agents' provider when the conversation is closed.
func (w *Workers) CurrentContext(ctx context.Context) (agent.Workers, error) {
	if err := ctx.Err(); err != nil {
		return agent.Workers{}, err
	}
	cfg := w.config()
	sc := cfg.Subagents
	level, _ := effort.Parse(sc.Effort)
	out := agent.Workers{Effort: level}
	if sc.Provider == "" && sc.Model == "" {
		out.Parallel = parallelFor(w.active().Provider.Preset, sc.MaxParallel)
		return out, nil
	}
	conn, kept, err := w.connect(ctx, cfg)
	if err != nil {
		return agent.Workers{}, err
	}
	out.Provider, out.MaxTokens = conn.Adapter, conn.Provider.MaxOutputTokens
	// The size set for the agents' model, as the config has it now, comes
	// before what the server said when they connected.
	out.ContextWindow = conn.ContextWindow
	if kept > 0 {
		out.ContextWindow = kept
	}
	out.Vision = conn.Provider.Vision
	out.CompactAt = agent.AutoCompactAt(agent.DefaultAutoCompact, out.ContextWindow)
	out.Parallel = parallelFor(conn.Provider.Preset, sc.MaxParallel)
	return out, nil
}

// Note tells the model what its agents run on, from the config alone:
// connecting just to say so would make the first message wait.
func (w *Workers) Note() string {
	cfg := w.config()
	sc := cfg.Subagents
	active := w.active()
	name, p := active.Name, active.Provider
	if q := cfg.Providers[sc.Provider]; q != nil {
		name, p = sc.Provider, *q
	}
	model := p.Model
	if sc.Model != "" {
		model = sc.Model
	}
	on := name
	switch {
	case sc.Provider == "" && sc.Model == "":
		on = "this conversation's own model"
	case model != "":
		on += " · " + model
	}
	return prompt.AgentsNote(on, parallelFor(p.Preset, sc.MaxParallel), p.Vision)
}

// connect returns the connection of the agents' provider, with their model,
// and the context size the config keeps for that model: 0 when it keeps
// none, and the server's word counts.
func (w *Workers) connect(ctx context.Context, cfg config.Config) (conn *Conn, kept int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	name, model := cfg.Subagents.Provider, cfg.Subagents.Model
	var p config.Provider
	switch {
	case name == "":
		active := w.active()
		name, p = active.Name, active.Provider
	case cfg.Providers[name] == nil:
		return nil, 0, fmt.Errorf("subagents.provider names %q, which isn't a configured provider", name)
	default:
		p = *cfg.Providers[name]
	}
	// Another model than the provider's own has its own context size, not
	// the provider's.
	p = p.WithModel(model)
	if q := cfg.Providers[name]; q != nil {
		// The config has the size kept for the model as it is now; the
		// conversation's connection, as it was when the session connected.
		p.ContextWindow = q.KeptContext(p.Model)
	}
	// A changed address, key or pin needs a new connection; the sizes don't.
	made := p
	made.ContextWindow, made.AutoCompactTokens, made.Models = 0, nil, nil
	if w.conn == nil || w.conn.Name != name || !reflect.DeepEqual(w.made, made) {
		conn, err := Connect(ctx, name, p, w.getenv)
		if err != nil {
			return nil, 0, err
		}
		w.secret(conn.APIKey)
		w.conn, w.made = conn, made
	}
	return w.conn, p.ContextWindow, nil
}

// parallelFor is how many agents run at once on a provider of a preset.
func parallelFor(preset string, configured int) int {
	if p, ok := FindPreset(preset); ok && p.Cloud {
		return max(configured, cloudParallel)
	}
	return max(configured, 1)
}

// SetWorkers saves what the agents run on: a provider, or "" for the
// conversation's; a model, or "" for that provider's own; and how hard they
// reason, or effort.Default for the conversation's at most medium.
func (m *Manager) SetWorkers(name, model string, level effort.Level) error {
	return m.SetWorkersContext(name, model, level, 0)
}

// SetWorkersContext saves what SetWorkers does and, in the same save, the
// context size of the agents' model on their provider, as SetContext does;
// 0 leaves the size as it is. It is what the picker of /provider workers
// saves: all of the choice, or none of it.
func (m *Manager) SetWorkersContext(name, model string, level effort.Level, contextWindow int) error {
	if name != "" {
		if err := m.exists(name); err != nil {
			return err
		}
	}
	if level == effort.UltraWorkflow {
		return errors.New("ultraworkflow is for the conversation, not for its agents")
	}
	if contextWindow != 0 {
		if name == "" {
			return errors.New("a context size is set for a model of a provider: name the provider the agents run on")
		}
		if contextWindow < MinContextWindow {
			return fmt.Errorf("a context size is at least %d tokens", MinContextWindow)
		}
	}
	return m.change(func(c *config.Config) {
		c.Subagents.Provider, c.Subagents.Model, c.Subagents.Effort = name, model, string(level)
		if contextWindow != 0 {
			setContext(c, name, model, contextWindow, nil)
		}
	})
}

// Models lists the models a configured provider's server offers, whether
// the session uses the provider or not: for choosing what agents run on.
func (m *Manager) Models(ctx context.Context, name string) ([]provider.ModelInfo, error) {
	if err := m.exists(name); err != nil {
		return nil, err
	}
	prov := *m.Config.Providers[name]
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if prov.Adapter == config.AdapterAnthropic {
		return claudeModels(ctx, &prov, m.keyOf(&prov))
	}
	a, err := provider.NewOpenAI(name, &prov, m.keyOf(&prov))
	if err != nil {
		return nil, err
	}
	return a.Models(ctx)
}

// AskModel asks a configured provider's server about one of its models, ""
// for the provider's own: how much context it has there (ServerContext) and
// the reasoning-effort levels it takes, nil when the server doesn't say. It
// loads no model.
func (m *Manager) AskModel(ctx context.Context, name, model string) (ContextReport, []effort.Level, error) {
	if err := m.exists(name); err != nil {
		return ContextReport{}, nil, err
	}
	conn, err := Connect(ctx, name, m.Config.Providers[name].WithModel(model), m.Getenv)
	if err != nil {
		return ContextReport{}, nil, err
	}
	report, err := conn.ServerContext(ctx)
	return report, conn.EffortLevels, err
}
