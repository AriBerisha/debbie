package ui

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"debbie/internal/config"
	"debbie/internal/effort"
	"debbie/internal/remote"
	"debbie/internal/setup"
)

// Reuse immutable slider choices across streaming frames. Estimating tokens
// walks the history, so refresh it between turns, never on each text delta.
type remoteTuning struct {
	view          *remote.Tuning
	status        StatusInfo
	auto, entries int
	effort        effort.Level
	levels        []effort.Level
}

func (f *fullscreen) remoteTuning() *remote.Tuning {
	cache := &f.rc.tuning
	status, auto, level := f.opts.Status, f.opts.AutoCompact, f.opts.Session.Effort()
	if cache.view == nil || cache.status != status || cache.auto != auto || cache.effort != level || !slices.Equal(cache.levels, f.opts.EffortLevels) {
		limit := status.Reported
		if limit < setup.MinContextWindow {
			limit = 0
		}
		view := &remote.Tuning{
			ID: f.rc.id(), Limit: limit, CompactAt: f.autoCompactAt(),
			Windows: remoteWindows(limit, status.ContextWindow),
			Levels:  []string{"default"},
		}
		// A provider may advertise arbitrary labels. Only expose levels
		// Debbie understands, in the same order as the terminal.
		view.Levels = append(view.Levels, string(effort.None))
		for _, l := range effort.Ladder {
			if len(f.opts.EffortLevels) == 0 || slices.Contains(f.opts.EffortLevels, l) {
				view.Levels = append(view.Levels, string(l))
			}
		}
		view.Levels = append(view.Levels, string(effort.UltraWorkflow))
		*cache = remoteTuning{view: view, status: status, auto: auto, effort: level, levels: slices.Clone(f.opts.EffortLevels), entries: -1}
	}
	used := f.lastContext
	if used > 0 {
		cache.entries = -1 // Invalidate any estimate from before this reply.
	} else if !f.busy && !f.changingProvider && (cache.entries != len(f.tr.entries) || f.rc.turn != 0) {
		cache.entries = len(f.tr.entries)
		used = f.opts.Session.Size()
	} else {
		return cache.view
	}
	if used != cache.view.Used {
		next := *cache.view
		next.Used = used
		cache.view = &next
	}
	return cache.view
}

// The standard presets start at 8k. Smaller local models still need room
// to move the slider when their reported limit is the only normal stop.
func remoteWindows(limit, current int) []int {
	windows := setup.ContextChoices(setup.ContextReport{PerRequest: limit}, current)
	if limit > 32768 || limit == 0 && current >= 8192 {
		return windows
	}
	for _, n := range []int{1024, 2048, 4096, 6144, 12288, 24576} {
		if (limit == 0 || n < limit) && n != current {
			windows = append(windows, n)
		}
	}
	slices.Sort(windows)
	return windows
}

// Browser choices are session-only. In particular, don't route them through
// contextArgs or autoCompact, which write the terminal's provider config.
// Validate the entire change before mutating any of the three settings.
func (f *fullscreen) applyRemoteTuning(a remote.Action) error {
	if f.busy || f.changingProvider || f.btwAsking() != nil {
		return errBusy
	}
	if f.activeSubagents() != 0 {
		return errors.New("Wait for this session’s subagents to finish before applying changes.")
	}
	if p, ok := f.panel.(*rcPanel); f.panel != nil && (!ok || p.stage != "link") {
		return errors.New("Finish the open terminal prompt first.")
	}
	if a.Window == nil && a.AutoCompact == nil && a.Effort == "" {
		return errInput
	}
	window, auto := f.opts.Status.ContextWindow, f.opts.AutoCompact
	if a.Window != nil {
		window = *a.Window
		if window < setup.MinContextWindow || window > math.MaxInt32 {
			return errors.New("Choose a context window between 1,024 and 2,147,483,647 tokens.")
		}
		if limit := f.remoteTuning().Limit; limit > 0 && window > limit && window != f.opts.Status.ContextWindow {
			return fmt.Errorf("This model reports a limit of %d tokens per request.", limit)
		}
	}
	if a.AutoCompact != nil {
		auto = *a.AutoCompact
		if auto != 0 && (auto < config.MinAutoCompactTokens || auto > math.MaxInt32) {
			return errors.New("Choose a threshold between 1,000 and 2,147,483,647 tokens or turn auto-compact off.")
		}
	}
	level := f.opts.Session.Effort()
	if a.Effort != "" {
		choice, ok := effort.Parse(a.Effort)
		if !ok || a.Kind == "tune" && !slices.Contains(f.remoteTuning().Levels, a.Effort) {
			return errors.New("Choose an available reasoning effort.")
		}
		level = choice
	}
	if window != f.opts.Status.ContextWindow || auto != f.opts.AutoCompact {
		f.opts.Status.ContextWindow, f.opts.AutoCompact = window, auto
		f.opts.Session.SetAutoCompact(f.autoCompactAt(), window)
		if f.opts.RememberContext != nil {
			f.opts.RememberContext(window, auto)
		}
	}
	if a.Effort != "" {
		f.opts.Session.SetEffort(level)
		f.refreshBanner()
	}
	if a.Kind == "tune" {
		f.flash("remote · context and effort settings updated")
	} else if a.Effort != "" {
		f.say("Reasoning effort: "+effortText(level, f.opts.EffortLevels), ink{})
	} else {
		f.say(f.remoteContextSummary(), ink{})
	}
	return nil
}

func (f *fullscreen) remoteContextSummary() string {
	size := "unknown"
	if window := f.opts.Status.ContextWindow; window > 0 {
		size = fmt.Sprintf("%d tokens", window)
	}
	compact := "off"
	if at := f.autoCompactAt(); at > 0 {
		compact = fmt.Sprintf("at %d tokens", at)
	}
	return fmt.Sprintf("About %s tokens in use · context window %s · auto-compact %s", kTokens(f.remoteTuning().Used), size, compact)
}

func (f *fullscreen) remoteContextArgs(arg string) error {
	fields := strings.Fields(arg)
	if len(fields) == 0 || arg == "show" {
		f.say(f.remoteContextSummary(), ink{})
		return nil
	}
	size, ok := setup.ParseContext(fields[0])
	if !ok || len(fields) > 2 {
		return errors.New("Use /context 128k or /context 128k 100k.")
	}
	a := remote.Action{Window: &size}
	if len(fields) == 2 {
		auto, ok := setup.ParseTokens(fields[1])
		if !ok {
			return errRemoteCompact
		}
		a.AutoCompact = &auto
	}
	return f.applyRemoteTuning(a)
}

var errRemoteCompact = errors.New("Use a token count such as 100k, on or off.")

func (f *fullscreen) remoteCompactArgs(value string) error {
	if value == "" || value == "show" {
		f.say(f.remoteContextSummary(), ink{})
		return nil
	}
	auto, ok := setup.ParseTokens(value)
	if !ok {
		return errRemoteCompact
	}
	return f.applyRemoteTuning(remote.Action{AutoCompact: &auto})
}
