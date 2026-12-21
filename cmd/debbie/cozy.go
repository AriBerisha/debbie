package main

import (
	"context"
	"errors"
	"os"

	"debbie/internal/agent"
	"debbie/internal/config"
	"debbie/internal/cost"
	"debbie/internal/effort"
	"debbie/internal/prompt"
	"debbie/internal/provider"
	"debbie/internal/sessions"
	"debbie/internal/setup"
	"debbie/internal/skills"
	"debbie/internal/tools"
	"debbie/internal/ui"
)

func projectTools(shell *tools.Shell) *tools.Registry {
	return tools.NewRegistry(
		tools.ReadFile{}, tools.WriteFile{}, tools.EditFile{},
		tools.ListDirectory{}, tools.Glob{}, tools.Grep{},
		tools.ShellTool{Shell: shell},
	)
}

// projectEnv describes a project, its shell and the state of its
// repository for the system prompt.
func projectEnv(ctx context.Context, w *tools.Workspace, shell *tools.Shell, redactor *config.Redactor) prompt.Env {
	env := prompt.CurrentEnv(w.Root())
	env.Shell = shell.Name + " (" + shell.Path + ")"
	env.Git = redactor.String(tools.GitStatus(ctx, w.Root(), shell.Env, 50))
	env.Listing = w.TopLevel(100)
	return env
}

// newSession starts a conversation in a project with the model of conn, as
// the config has it.
func newSession(conn *setup.Conn, cfg *config.Config, env prompt.Env, registry *tools.Registry, w *tools.Workspace,
	redactor *config.Redactor, prices *cost.Table) *agent.Session {
	p := conn.Provider
	s := agent.New(conn.Adapter, prompt.System(env, p.SystemPromptAppend), p.MaxOutputTokens)
	s.SetTools(registry, &tools.Env{Workspace: w, Files: tools.NewFileTracker()})
	s.SetRedactor(redactor.String)
	level, _ := effort.Parse(p.ReasoningEffort) // validated with the config
	s.SetEffort(level)
	s.SetReasoningBudget(p.ReasoningBudgetTokens)
	if cfg.MaxTurns > 0 {
		s.SetMaxTurns(cfg.MaxTurns)
	}
	// Costs (SPEC §12, /cost): every request's usage is added up and priced.
	s.SetLedger(agent.NewLedger(prices))
	return s
}

// newCozy is a top-level conversation. Start with a fresh agent, ledger,
// permission set and file tracker. Don't inherit the terminal's history,
// live browser, desktop controls, MCP processes or mutable settings.
func newCozy(ctx context.Context, conn setup.Conn, cfg *config.Config, shell tools.Shell, w *tools.Workspace,
	redactor *config.Redactor, prices *cost.Table, tasks *agent.TaskTool) (ui.ChatOptions, error) {
	switch p := conn.Adapter.(type) {
	case *provider.OpenAI:
		conn.Adapter = p.Snapshot()
	case *provider.Anthropic:
		conn.Adapter = p.Snapshot()
	default:
		return ui.ChatOptions{}, errors.New("This provider cannot open a separate session.")
	}
	// Keep copies of the two providers workers can use. Settings maps in
	// a provider are read-only and SwitchModel copies them before editing.
	settings := &config.Config{Subagents: cfg.Subagents, Providers: make(map[string]*config.Provider), AutoCompactTokens: cfg.AutoCompactTokens}
	for _, name := range []string{conn.Name, cfg.Subagents.Provider} {
		if p := cfg.Providers[name]; p != nil {
			prov := *p
			settings.Providers[name] = &prov
		}
	}
	workers := setup.NewWorkers(func() config.Config { return *settings }, os.Getenv, redactor.Add, func() *setup.Conn { return &conn })
	env := projectEnv(ctx, w, &shell, redactor)
	registry := projectTools(&shell)
	registry.Add(agent.AskTool{})
	p := conn.Provider
	s := newSession(&conn, cfg, env, registry, w, redactor, prices)
	s.SetVision(func() bool { return conn.Provider.Vision })
	s.SetAgentNote(workers.Note)
	task := agent.NewTaskTool(s, func(full bool) string { return prompt.Subagent(env, full) },
		func() (agent.Workers, error) { return workers.CurrentContext(ctx) }, settings.Subagents.MaxTurns)
	task.Alongside(ctx, tasks)
	registry.Add(task)

	opts := ui.ChatOptions{
		Session: s, Files: w, Workspace: w.Root(), Redactor: redactor, Prices: prices,
		Status: ui.StatusInfo{Provider: conn.Name, Model: p.Model, ContextWindow: conn.ContextWindow, Reported: conn.Reported},
		Skills: skills.NewSet(), EffortLevels: conn.EffortLevels, AutoCompact: conn.AutoCompact,
		Models: conn.Models,
		RememberContext: func(window, auto int) {
			// SetModel keeps per-model settings in this private connection.
			conn.ContextWindow, conn.AutoCompact = window, auto
			conn.Provider.ContextWindow, conn.Provider.AutoCompactTokens = window, &auto
		},
		SetModel: func(ctx context.Context, model string) (*setup.Conn, string, error) {
			previous := conn.Provider
			previous.ContextWindow = conn.ContextWindow
			warning, err := conn.SetModel(ctx, model)
			if err == nil {
				// Keep this conversation's context and compaction settings
				// as it switches back and forth without touching config.
				previous.SwitchModel(model, conn.Reported)
				conn.Provider.Models = previous.Models
				conn.Provider.AutoCompactTokens = previous.AutoCompactTokens
				conn.Provider.ContextWindow = conn.ContextWindow
				conn.AutoCompact = agent.DefaultAutoCompact
				if settings.AutoCompactTokens != nil {
					conn.AutoCompact = *settings.AutoCompactTokens
				}
				if previous.AutoCompactTokens != nil {
					conn.AutoCompact = *previous.AutoCompactTokens
				}
				if conn.ContextWindow > 0 && conn.Provider.MaxOutputTokens >= conn.ContextWindow {
					conn.Provider.MaxOutputTokens = 0
				}
				s.SetMaxTokens(conn.Provider.MaxOutputTokens)
			}
			return &conn, warning, err
		},
	}
	if root, err := sessions.Root(); err == nil {
		opts.Sessions = sessions.NewRecorder(root, w.Root(), redactor.String, func() (string, string) { return conn.Name, conn.Provider.Model })
		s.SetRecorder(opts.Sessions)
	} else {
		opts.Warnings = append(opts.Warnings, "This conversation cannot be saved for /resume.")
	}
	return opts, nil
}
