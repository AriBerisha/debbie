package setup

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"debbie/internal/agent"
	"debbie/internal/config"
	"debbie/internal/provider"
)

// Edit changes an existing provider one setting at a time (SPEC §6.1): a
// menu lists its settings with their values now, and the one picked is
// asked about alone, checked where it can be, and saved at once. The
// endpoint and the key stay as they are unless picked. "Run the whole
// setup again" is the wizard, as for /provider add, starting from this
// provider's settings. It reports whether anything was changed.
func (m *Manager) Edit(ctx context.Context, p Prompter, name string) (changed bool, err error) {
	if err := m.exists(name); err != nil {
		return false, err
	}
	for {
		prov := m.Config.Providers[name]
		items := m.editItems(name, prov)
		c := Choice{Question: "Edit " + name + ": what do you want to change?"}
		for i, it := range items {
			c.Options = append(c.Options, Option{Label: it.label, Detail: it.detail, Key: it.key})
			if changed && it.key == "done" {
				c.Default = i
			}
		}
		i, _, err := pick(p, c)
		if err != nil {
			if changed && errors.Is(err, ErrCancelled) {
				return true, nil // what was changed is saved
			}
			return changed, err
		}
		item := items[i]
		if item.key == "done" {
			if !changed {
				p.Say("Nothing changed.")
			}
			return changed, nil
		}
		done, err := item.run(ctx, p)
		switch {
		case errors.Is(err, ErrCancelled):
			p.Say("  That stays as it was.")
		case err != nil:
			return changed, err
		case done:
			changed = true
		}
	}
}

// editItem is a line of the edit menu.
type editItem struct {
	key, label, detail string
	// run asks about the setting and saves it; it reports whether it
	// changed anything.
	run func(ctx context.Context, p Prompter) (bool, error)
}

func (m *Manager) editItems(name string, prov *config.Provider) []editItem {
	preset, _ := FindPreset(prov.Preset)
	claude := prov.Adapter == config.AdapterAnthropic
	var items []editItem
	add := func(key, label, detail string, run func(ctx context.Context, p Prompter) (bool, error)) {
		items = append(items, editItem{key, label, detail, run})
	}
	endpoint := prov.BaseURL
	if prov.TLSPinSHA256 != "" {
		endpoint += " · certificate pinned"
	}
	add("url", "Endpoint", endpoint, func(ctx context.Context, p Prompter) (bool, error) { return m.editURL(ctx, p, name) })
	add("key", "API key", m.keyDetail(prov), func(ctx context.Context, p Prompter) (bool, error) { return m.editKey(ctx, p, name) })
	add("model", "Model", prov.Model, func(ctx context.Context, p Prompter) (bool, error) { return m.editModel(ctx, p, name) })
	size := "unknown"
	if prov.ContextWindow > 0 {
		size = kTokens(prov.ContextWindow) + " tokens"
	}
	add("context", "Context size", size+" · /context shows what the server says", func(ctx context.Context, p Prompter) (bool, error) {
		return m.editContext(ctx, p, name)
	})
	at := m.AutoCompactFor(name)
	auto := "off"
	if n := agent.AutoCompactAt(at, prov.ContextWindow); n > 0 {
		auto = "at " + kTokens(n) + " tokens"
	}
	add("autocompact", "Auto-compaction", auto, func(ctx context.Context, p Prompter) (bool, error) {
		return m.editWith(name, p, func(w *Wizard, next, old *config.Provider) error { return w.askAutoCompact(next, old) })
	})
	if !claude {
		add("vision", "Sees images", map[bool]string{true: "yes", false: "no"}[prov.Vision], func(ctx context.Context, p Prompter) (bool, error) {
			return m.editWith(name, p, func(w *Wizard, next, old *config.Provider) error {
				var err error
				next.Vision, err = yesNo(p, "Can "+next.Model+" see images (a vision model)? Then it gets screenshots of your desktop and the browser, and can use the mouse and keyboard, as you allow.", old.Vision)
				return err
			})
		})
	}
	if preset.Props || prov.ReasoningBudgetTokens > 0 {
		add("budget", "Reasoning budget", describeBudget(prov.ReasoningBudgetTokens), func(ctx context.Context, p Prompter) (bool, error) {
			return m.editWith(name, p, func(w *Wizard, next, old *config.Provider) error { return w.askReasoningBudget(next, old) })
		})
	}
	if m.Config.DefaultProvider != name {
		add("default", "Make it the default", "the provider sessions start with", func(ctx context.Context, p Prompter) (bool, error) {
			if err := m.SetDefault(name); err != nil {
				return false, err
			}
			p.Say("  ✓ " + name + " is now the default provider.")
			return true, nil
		})
	}
	add("setup", "Run the whole setup again", "every step, as when it was added, starting from these settings", func(ctx context.Context, p Prompter) (bool, error) {
		return true, m.setupAgain(ctx, p, name)
	})
	add("done", "Done", "", nil)
	return items
}

// keyDetail says where a provider's API key comes from, never the key.
func (m *Manager) keyDetail(prov *config.Provider) string {
	switch {
	case prov.APIKeyEnv != "":
		state := "not set here"
		if m.Getenv != nil && m.Getenv(prov.APIKeyEnv) != "" {
			state = "set"
		}
		return "from " + prov.APIKeyEnv + " (" + state + ")"
	case prov.APIKey != "":
		return "stored in the config file"
	}
	return "none"
}

// keyOf is the key a provider sends.
func (m *Manager) keyOf(prov *config.Provider) string {
	if prov.APIKeyEnv != "" && m.Getenv != nil {
		return m.Getenv(prov.APIKeyEnv)
	}
	return prov.APIKey
}

// editWith asks about a setting with ask, which changes next, a copy of
// the provider, and saves it.
func (m *Manager) editWith(name string, p Prompter, ask func(w *Wizard, next, old *config.Provider) error) (bool, error) {
	old := m.Config.Providers[name]
	next := *old
	if err := ask(m.wizard(p), &next, old); err != nil {
		return false, err
	}
	return m.save(p, name, &next)
}

// save stores a provider changed in the menu and says so.
func (m *Manager) save(p Prompter, name string, next *config.Provider) (bool, error) {
	err := m.change(func(cfg *config.Config) { cfg.Providers[name] = next })
	if err != nil {
		return false, err
	}
	p.Say("  ✓ Saved.")
	return true, nil
}

// editURL changes the endpoint, keeping the key, and checks that the
// server answers there with the model.
func (m *Manager) editURL(ctx context.Context, p Prompter, name string) (bool, error) {
	old := m.Config.Providers[name]
	w := m.wizard(p)
	raw, err := w.askURL(old.BaseURL)
	if err != nil {
		return false, err
	}
	if raw == old.BaseURL {
		p.Say("  The endpoint stays " + raw + ".")
		return false, nil
	}
	next := *old
	next.BaseURL, next.TLSPinSHA256 = raw, ""
	if strings.HasPrefix(raw, "https://") {
		if next.TLSPinSHA256, err = w.trust(ctx, raw); err != nil {
			return false, err
		}
	}
	models, err := m.listModels(ctx, p, &next)
	switch {
	case err != nil:
		p.Say("  ! " + err.Error())
		if ok, err := yesNo(p, "Save the endpoint anyway?", false); err != nil || !ok {
			return false, err
		}
	case len(models) > 0 && !slices.ContainsFunc(models, func(mi provider.ModelInfo) bool { return mi.ID == next.Model }):
		p.Say("  ! the server there doesn't list " + next.Model)
		if err := m.chooseModel(ctx, p, &next, old, models); err != nil {
			return false, err
		}
	default:
		p.Say("  ✓ the server answers, with " + next.Model)
	}
	return m.save(p, name, &next)
}

// listModels asks a provider's server for its models, which also checks
// the endpoint and the key. A llama-server or vLLM whose API lives under
// /v1 is moved there, after asking.
func (m *Manager) listModels(ctx context.Context, p Prompter, prov *config.Provider) ([]provider.ModelInfo, error) {
	key := m.keyOf(prov)
	if prov.Adapter == config.AdapterAnthropic {
		return claudeModels(ctx, prov, key)
	}
	preset, _ := FindPreset(prov.Preset)
	u, _ := url.Parse(prov.BaseURL)
	pr := &prober{name: u.Host, prov: prov, key: key, preset: preset}
	models, alt, err := pr.models(ctx)
	if err == nil && alt != "" {
		use, err := yesNo(p, "The API answers at "+alt+". Use that URL?", true)
		if err != nil {
			return nil, err
		}
		if use {
			prov.BaseURL = alt
		}
	}
	return models, err
}

// editKey changes where the API key comes from, or the key, keeping the
// endpoint, and checks it.
func (m *Manager) editKey(ctx context.Context, p Prompter, name string) (bool, error) {
	old := m.Config.Providers[name]
	next := *old
	next.APIKey, next.APIKeyEnv = "", ""
	preset, _ := FindPreset(old.Preset)
	w := m.wizard(p)
	var key string
	var err error
	if old.Adapter == config.AdapterAnthropic {
		key, err = w.cloudKey(&next, preset, old)
	} else {
		key, err = w.askKey(&next, preset, old)
	}
	if err != nil {
		return false, err
	}
	if next.APIKey == old.APIKey && next.APIKeyEnv == old.APIKeyEnv {
		p.Say("  The key stays as it was.")
		return false, nil
	}
	if key != "" || next.APIKeyEnv == "" {
		if _, err := m.listModels(ctx, p, &next); err != nil {
			p.Say("  ! " + err.Error())
			if ok, err := yesNo(p, "Save the key anyway?", false); err != nil || !ok {
				return false, err
			}
		} else {
			p.Say("  ✓ the server takes it")
		}
	}
	return m.save(p, name, &next)
}

// editModel switches the provider to another model the server lists, or
// one typed in. The model it had keeps its context size and
// auto-compaction, for when it comes back (config.Provider.SwitchModel).
func (m *Manager) editModel(ctx context.Context, p Prompter, name string) (bool, error) {
	old := m.Config.Providers[name]
	next := *old
	models, err := m.listModels(ctx, p, &next)
	if err != nil {
		p.Say("  ! can't list the models: " + err.Error())
	}
	if err := m.chooseModel(ctx, p, &next, old, models); err != nil {
		return false, err
	}
	if next.Model == old.Model {
		p.Say("  The model stays " + old.Model + ".")
		return false, nil
	}
	return m.save(p, name, &next)
}

// chooseModel asks which model next uses, from models, and switches it.
func (m *Manager) chooseModel(ctx context.Context, p Prompter, next, old *config.Provider, models []provider.ModelInfo) error {
	w := m.wizard(p)
	if next.Adapter == config.AdapterAnthropic {
		info, err := w.claudeModel(next, models, old)
		if err != nil {
			return err
		}
		effort := next.ReasoningEffort
		was := *next
		fillClaude(next, info, &was)
		next.Model, next.ContextWindow = was.Model, was.ContextWindow
		next.SwitchModel(info.ID, info.ContextWindow)
		next.ReasoningEffort = effort
		return nil
	}
	c := Choice{Question: "Which model?", Other: "Another model, by its ID"}
	for i, mi := range models {
		detail := ""
		if mi.ContextWindow > 0 {
			detail = kTokens(mi.ContextWindow) + " context"
		}
		if mi.ID == old.Model {
			detail = strings.TrimPrefix(detail+" · in use", " · ")
			c.Default = i
		}
		c.Options = append(c.Options, Option{Label: mi.ID, Detail: detail, Key: mi.ID})
	}
	if len(models) == 0 {
		id, err := askDefault(p, "Model", old.Model, nonEmpty("type the model's name"))
		if err != nil {
			return err
		}
		next.SwitchModel(id, 0)
		return nil
	}
	i, typed, err := pick(p, c)
	if err != nil {
		return err
	}
	id, reported := typed, 0
	if i >= 0 {
		id, reported = models[i].ID, models[i].ContextWindow
	}
	next.SwitchModel(id, reported)
	return nil
}

// editContext changes the model's context size: what the server says it
// takes per request is offered first.
func (m *Manager) editContext(ctx context.Context, p Prompter, name string) (bool, error) {
	old := m.Config.Providers[name]
	var report ContextReport
	if conn, err := Connect(ctx, name, *old, m.Getenv); err == nil {
		report, _ = conn.ServerContext(ctx)
	}
	switch {
	case report.PerRequest > 0:
		p.Say(fmt.Sprintf("  ✓ the server takes %s tokens per request (%s)", kTokens(report.PerRequest), report.Source))
	case ctx.Err() != nil:
		return false, ctx.Err()
	default:
		p.Say("  The server doesn't say how much context the model has.")
	}
	rec := RecommendedContext(report, old.ContextWindow)
	c := Choice{Question: "Context size of " + old.Model + "?", Other: "Another size (such as 96k)"}
	for i, n := range ContextChoices(report, old.ContextWindow) {
		var about []string
		if n == rec {
			about = append(about, "recommended")
		}
		if report.PerRequest > 0 && n > report.PerRequest {
			about = append(about, "more than the server takes")
		}
		if n == old.ContextWindow {
			about = append(about, "as it is now")
			c.Default = i
		}
		c.Options = append(c.Options, Option{Label: kTokens(n) + " tokens", Detail: strings.Join(about, " · "), Key: fmt.Sprint(n)})
		if n == rec && old.ContextWindow == 0 {
			c.Default = i
		}
	}
	for {
		i, typed, err := pick(p, c)
		if err != nil {
			return false, err
		}
		n := 0
		if i < 0 {
			var ok bool
			if n, ok = ParseContext(typed); !ok {
				p.Say(fmt.Sprintf("  ! give a number of tokens such as 131072 or 128k, at least %d", MinContextWindow))
				continue
			}
		} else {
			fmt.Sscan(c.Options[i].Key, &n)
		}
		if n == old.ContextWindow {
			p.Say("  The context size stays " + kTokens(n) + ".")
			return false, nil
		}
		if err := m.SetContext(name, old.Model, n, nil); err != nil {
			return false, err
		}
		p.Say("  ✓ Saved.")
		return true, nil
	}
}

// setupAgain runs the wizard on an existing provider, every step, its
// settings the defaults, and saves the result.
func (m *Manager) setupAgain(ctx context.Context, p Prompter, name string) error {
	if err := m.exists(name); err != nil {
		return err
	}
	res, err := m.wizard(p).Run(ctx, name)
	if err != nil {
		return err
	}
	if err := m.put(res); err != nil {
		return err
	}
	p.Say("  ✓ Saved " + summary(res.Name, res.Provider, res.MakeDefault))
	return nil
}
