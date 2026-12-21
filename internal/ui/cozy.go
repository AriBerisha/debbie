package ui

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"debbie/internal/config"
	"debbie/internal/remote"
)

// A single terminal event loop owns the whole group. Each Cozy session has
// its own conversation, approvals, interruption, agent views and activity.
// Only the terminal conversation owns the listener and keyboard.
const maxCozySessions = 6

type cozyGroup struct {
	sessions []*fullscreen
	selected *fullscreen
	next     uint64
	serial   uint64
	nav      *remote.Navigation
}

func (f *fullscreen) initCozy() {
	f.rc.number = 1
	f.rc.group = &cozyGroup{sessions: []*fullscreen{f}, selected: f, next: 1}
}

func (g *cozyGroup) create(a remote.Action) error {
	root := g.sessions[0]
	if root.opts.NewCozy == nil || root.rc.files == nil {
		return errLocal
	}
	if root.changingProvider {
		return errBusy
	}
	if a.Model != "" && a.Model != root.opts.Status.Model &&
		(root.rc.models == nil || root.opts.SetModel == nil || !slices.Contains(root.rc.models.Names, a.Model)) {
		return errStale
	}
	if len(g.sessions) >= maxCozySessions {
		return errors.New("Close another Cozy session first.")
	}
	title, err := cozyTitle(a.Text)
	if err != nil {
		return err
	}
	if !safeInput(a.Folder) {
		return errInput
	}
	w, files, err := root.rc.files.Project(a.Folder)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	opts, err := root.opts.NewCozy(ctx, w)
	if err != nil {
		cancel()
		return err
	}
	switch root.opts.Session.Mode() {
	case config.ApprovalPlan:
		opts.Session.SetMode(config.ApprovalPlan)
	case config.ApprovalEditor:
		if reg := opts.Session.Tools(); reg != nil {
			reg.Remove("shell")
		}
	}
	// No keyboard, rendering loop, editor history or separate listener.
	child := newFullscreen(&chat{Console: root.Console, opts: opts}, nil, root.size)
	child.posts, child.closed = root.posts, ctx.Done()
	g.next++
	folder := a.Folder
	if folder == "." {
		folder = ""
	}
	child.rc = &remoteSession{
		group: g, number: g.next, folder: folder, files: files, title: title, shutdown: cancel,
	}
	if title != "" && opts.Sessions != nil {
		opts.Sessions.Rename(title)
	}
	g.sessions = append(g.sessions, child)
	g.selected = child
	if a.Model != "" && a.Model != child.opts.Status.Model {
		child.switchModel(a.Model)
	}
	return nil
}

func cozyTitle(text string) (string, error) {
	name := strings.Join(strings.Fields(text), " ")
	if !safeInput(text) || utf8.RuneCountInString(name) > 70 {
		return "", errors.New("Use a session name up to 70 characters long.")
	}
	return name, nil
}

func (f *fullscreen) closeCozy() {
	if f.rc.shutdown == nil { // terminal work survives /rc off
		return
	}
	f.rc.shutdown()
	if f.rc.stopListing != nil {
		f.rc.stopListing()
	}
	if f.cancel != nil {
		f.cancel()
	}
	if f.btwCancel != nil {
		f.btwCancel()
	}
	f.forgetSubagents()
}

func (g *cozyGroup) action(a remote.Action) error {
	f := g.selected
	r := f.rc
	if a.Session != r.number {
		return errStale
	}
	switch a.Kind {
	case "new":
		return g.create(a)
	case "switch":
		for _, other := range g.sessions {
			if other.rc.number == a.ID {
				g.selected = other
				return nil
			}
		}
		return errStale
	case "close":
		if f == g.sessions[0] {
			return errLocal
		}
		f.closeCozy()
		index := slices.Index(g.sessions, f)
		g.sessions = slices.Delete(g.sessions, index, index+1)
		g.selected = g.sessions[0]
		return nil
	case "rename":
		name, err := cozyTitle(a.Text)
		if err != nil {
			return err
		}
		if name == "" {
			return errInput
		}
		r.title = name
		if rec := f.opts.Sessions; rec != nil {
			rec.Rename(name)
		}
		return nil
	case "inspect":
		if a.Agent != 0 && f.views[a.Agent] == nil {
			return errStale
		}
		r.agent = a.Agent
		return nil
	case "agentSend", "agentStop":
		v := f.views[a.Agent]
		if r.agent != a.Agent || v == nil || v.state.Agent == nil {
			return errStale
		}
		if a.Kind == "agentStop" {
			if v.state.Done {
				return errStale
			}
			v.state.Agent.Stop()
		} else {
			text := strings.TrimSpace(a.Text)
			if !safeInput(text) || len(text) > 4000 || text == "" {
				return errInput
			}
			if f.changingProvider {
				return errBusy
			}
			f.tellSubagent(v, text)
		}
		return nil
	case "models":
		return f.remoteModels()
	case "newModels":
		return g.sessions[0].remoteModels()
	case "model":
		return f.remoteModel(a.Text)
	}
	return f.remoteAction(a)
}

func (f *fullscreen) beginProviderChange() {
	f.changingProvider = true
	f.invalidateRemoteModels()
}

// Drop a cached catalog synchronously. Even a provider change that finishes
// between two UI frames must invalidate the old provider's model IDs.
func (f *fullscreen) invalidateRemoteModels() {
	if r := f.rc; r != nil && r.shutdown == nil {
		r.models = nil
		if r.stopListing != nil {
			r.stopListing()
			r.stopListing = nil
		}
	}
}

func (f *fullscreen) remoteModels() error {
	r := f.rc
	listModels := f.opts.Models
	if f.changingProvider {
		return errBusy
	}
	if r.shutdown == nil {
		if f.opts.CozyModels == nil {
			return errLocal
		}
		listModels = f.opts.CozyModels()
	}
	if listModels == nil || f.opts.SetModel == nil {
		return errLocal
	}
	if r.models != nil && (r.models.Loading || time.Since(r.loaded) < 15*time.Second) {
		return nil
	}
	loading := &remote.ModelList{Loading: true}
	r.models = loading
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	r.stopListing = cancel
	go func() {
		defer cancel()
		list, err := listModels(ctx)
		f.post(func() {
			if r.models != loading || f.rc != r {
				return
			}
			r.stopListing = nil
			r.loaded = time.Now()
			m := &remote.ModelList{}
			for _, model := range list {
				if len(m.Names) >= 256 {
					break
				}
				if id := model.ID; id != "" && len(id) <= 256 && safeInput(id) && f.redact(id) == id {
					m.Names = append(m.Names, id)
				}
			}
			if err != nil || len(m.Names) == 0 {
				m.Error = "The provider could not list its models. The current model is still available."
			}
			r.models = m
		})
	}()
	return nil
}

// Model changes are private to a separate session. Require an ID returned
// by its provider and never save a new default to the user's config.
func (f *fullscreen) remoteModel(name string) error {
	r := f.rc
	if r.shutdown == nil || f.opts.SetModel == nil {
		return errLocal
	}
	if f.busy || f.activeSubagents() != 0 || f.btwAsking() != nil || f.panel != nil {
		return errBusy
	}
	if r.models == nil || !slices.Contains(r.models.Names, name) {
		return errors.New("Choose a model listed by this provider.")
	}
	f.switchModel(name)
	return nil
}

func (g *cozyGroup) navigation() *remote.Navigation {
	n := remote.Navigation{Limit: maxCozySessions}
	if g.sessions[0].opts.NewCozy == nil || g.sessions[0].rc.files == nil {
		n.Limit = 1
	}
	for i, f := range g.sessions {
		r := f.rc
		title := r.title
		if title == "" {
			title = f.opts.Sessions.CurrentTitle()
		}
		if title == "" {
			if i == 0 {
				title = "Terminal"
			} else if r.folder != "" {
				title = filepath.Base(r.folder)
			} else {
				title = "New session"
			}
		}
		info := remote.SessionInfo{ID: r.number, Title: shortLabel(f.redact(title), 70), Folder: r.folder,
			Model: f.redact(f.opts.Status.Model), Status: "idle", Terminal: i == 0, Workers: f.activeSubagents(),
			CanSwitch: i != 0 && f.opts.Models != nil && f.opts.SetModel != nil}
		switch f.panel.(type) {
		case *approvalPanel, *askPanel:
			info.Status = "waiting"
		default:
			if f.busy || info.Workers > 0 || f.btwAsking() != nil {
				info.Status = "working"
			}
		}
		n.Sessions = append(n.Sessions, info)
	}
	f := g.selected
	for _, v := range f.subagentList(true) {
		s := v.state
		if len(n.Agents) >= 64 && s.Done && s.ID != f.rc.agent {
			continue
		}
		item := remote.AgentInfo{ID: s.ID, Name: shortLabel(f.redact(s.Description), 100), Full: s.Full, Background: s.Background, Calls: len(s.Calls), Status: "working"}
		if !s.Started.IsZero() {
			item.Started = s.Started.UnixMilli()
		}
		switch {
		case s.Done && s.Err != "":
			item.Status = "stopped"
		case s.Done:
			item.Status = "done"
		case s.Waiting:
			item.Status = "queued"
		}
		if a, ok := f.panel.(*approvalPanel); ok && a.run.AgentID == s.ID {
			item.Status = "waiting"
		}
		n.Agents = append(n.Agents, item)
	}
	if g.nav == nil || !slices.Equal(g.nav.Sessions, n.Sessions) || !slices.Equal(g.nav.Agents, n.Agents) {
		g.nav = &n
	}
	return g.nav
}

func shortLabel(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit-1]) + "…"
}
