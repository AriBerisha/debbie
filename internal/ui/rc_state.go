package ui

import (
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"debbie/internal/agent"
	"debbie/internal/remote"
)

// The terminal event loop is the only reader of UI state. A tick coalesces
// token deltas, publishing only changes to immutable browser messages.
type remoteMirror struct {
	log, sublog    remoteLog
	turn           uint64
	started        time.Time
	asking         panel
	pending        *remote.Pending
	aside          *btwExchange
	asideMessage   *remote.Message
	planFromRemote bool
}

type remoteLog struct {
	cache     map[*entry]remoteEntry
	last      []*entry
	messages  []*remote.Message
	truncated bool
}

type remoteEntry struct {
	revision uint64
	message  *remote.Message
}

func (r *remoteSession) id() uint64 { r.group.serial++; return r.group.serial }

func (f *fullscreen) publishRemote() {
	r := f.rc
	if r == nil {
		return
	}
	st := r.server.Status()
	switch {
	case st.Closed:
		f.stopRemote()
		f.flash("remote listener stopped")
		return
	case st.SignedIn != r.status.SignedIn:
		if st.SignedIn {
			f.flash("browser signed in")
		} else {
			// Keep the actual conversations running but drop the copies
			// prepared for the browser. Rebuild from the latest transcript
			// and assign fresh approval IDs at the next sign-in.
			r.server.Publish(remote.State{}, nil, nil)
			for _, session := range r.group.sessions {
				view := session.rc
				view.log, view.sublog = remoteLog{}, remoteLog{}
				view.tuning = remoteTuning{}
				view.asking, view.pending = nil, nil
			}
			f.flash("remote browser locked")
		}
	}
	r.status = st
	if !st.SignedIn {
		return
	}
	server := r.server
	project := f.redact(filepath.Base(f.opts.Workspace))
	f = r.group.selected
	r = f.rc
	s := f.opts.Session
	state := remote.State{
		Navigation: r.group.navigation(), Session: r.number, Folder: r.folder, Project: project,
		Scope: r.files, Window: f.opts.Status.ContextWindow, Models: r.models, NewModels: r.group.sessions[0].rc.models,
		Tuning:    f.remoteTuning(),
		Workspace: f.redact(filepath.Base(f.opts.Workspace)), Model: f.redact(f.opts.Status.Model),
		Provider: f.redact(f.opts.Status.Provider), Mode: s.Mode(), Effort: f.effortShown(), Web: s.Web(),
		Usage: f.redact(strings.Join(f.appendUsage(nil), " · ")), Files: r.files != nil,
	}
	if r.shutdown == nil {
		state.Models = nil
	}
	if f.busy {
		if r.started != f.turnStart || r.turn == 0 {
			r.started, r.turn = f.turnStart, r.id()
		}
		state.Activity, state.Turn = f.redact(f.activity), r.turn
	} else {
		r.turn = 0
	}
	if r.asking != f.panel {
		r.asking = f.panel
		r.pending = f.remotePrompt()
	}
	state.Pending = r.pending
	if a, ok := f.panel.(*approvalPanel); ok && a.noting {
		state.Pending = nil
	}

	messages, truncated := r.log.render(f, f.tr.entries)
	state.Truncated = truncated
	var sublog []*remote.Message
	if v := f.views[r.agent]; v != nil {
		state.Agent = r.agent
		sublog, state.AgentTruncated = r.sublog.render(f, v.tr.entries)
	} else {
		r.agent = 0
		r.sublog = remoteLog{}
	}
	if x := r.aside; x != nil {
		text := x.answer
		if x.err != "" {
			text = x.err
		} else if x.stopped {
			text += "\nInterrupted."
		} else if x.answering && text == "" {
			text = "Thinking…"
		}
		m := remote.Message{ID: r.asideMessage.ID, Kind: "aside", Text: remoteLimit(f.redact(text), 65536), Detail: f.redact(x.question)}
		if *r.asideMessage != m {
			r.asideMessage = &m
		}
		messages = append(slices.Clip(messages), r.asideMessage)
	}
	server.Publish(state, messages, sublog)
}

func (l *remoteLog) render(f *fullscreen, entries []*entry) ([]*remote.Message, bool) {
	// Cap both the entry count and total wire payload. A sleeping phone
	// can always reconnect from a bounded snapshot after a long turn.
	r := f.rc
	truncated := len(entries) > 181
	if truncated {
		entries = entries[len(entries)-180:]
	}
	if slices.Equal(entries, l.last) {
		unchanged := true
		for e, item := range l.cache {
			if e.revision != item.revision {
				unchanged = false
				break
			}
		}
		if unchanged {
			return l.messages, l.truncated
		}
	}
	cache := make(map[*entry]remoteEntry, len(entries))
	var messages []*remote.Message
	total := 0
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		item, found := l.cache[e]
		if !found || item.revision != e.revision {
			id := uint64(0)
			if item.message != nil {
				id = item.message.ID
			}
			if id == 0 {
				id = r.id()
			}
			item = remoteEntry{revision: e.revision, message: f.remoteMessage(e, id)}
		}
		cache[e] = item
		if m := item.message; m != nil {
			total += len(m.Text) + len(m.Detail) + len(m.Preview) + len(m.Output) + len(m.Path)
			if total > 1<<20 {
				truncated = true
				break
			}
			messages = append(messages, m)
		}
	}
	l.cache = cache
	slices.Reverse(messages)
	l.last, l.messages, l.truncated = slices.Clone(entries), messages, truncated
	return messages, truncated
}

func remoteLimit(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit] + "\n… See the terminal for the rest."
}

func (f *fullscreen) remoteMessage(e *entry, id uint64) *remote.Message {
	m := &remote.Message{ID: id}
	switch b := e.b.(type) {
	case *userBlock:
		m.Kind, m.Text = "user", b.text
		var notes []string
		for _, a := range b.attached {
			notes = append(notes, a.text)
		}
		m.Detail = strings.Join(notes, "\n")
	case *replyBlock:
		m.Kind, m.Text = "assistant", b.text.String()
		// The live answer has already passed through the split-secret
		// redactor. Provider reasoning and internal notes stay local.
		if m.Text == "" {
			return nil
		}
	case *toolBlock:
		run := b.run
		m.Kind, m.Tool, m.Text, m.Detail = "tool", run.Name, run.Summary, run.Display
		m.Preview, m.Output = run.Preview, run.Output
		if b.sub != nil {
			m.Agent = b.sub.ID
		}
		switch {
		case b.state == toolAsking:
			m.Status = "waiting"
		case b.state == toolRunning:
			m.Status = "running"
		case run.Status == agent.RunDenied:
			m.Status = "denied"
		case run.Status == agent.RunCancelled:
			m.Status = "cancelled"
		case run.Status == agent.RunFailed:
			m.Status, m.Detail = "failed", run.Error
		case run.Warn:
			m.Status = "warning"
		default:
			m.Status = "done"
			if len(run.Outside) == 0 {
				m.Path = run.File
			}
		}
	case *noteBlock:
		m.Kind, m.Text = "note", spansText(b.spans)
	case *dividerBlock:
		m.Kind, m.Text = "note", b.text
	case *goalBlock:
		m.Kind, m.Text = "note", "Goal · "+b.text
	default:
		return nil // no banner, settings, pickers or local help
	}
	m.Text = remoteLimit(f.redact(m.Text), 96<<10)
	m.Detail = remoteLimit(f.redact(m.Detail), 8192)
	m.Output = remoteLimit(f.redact(m.Output), 32<<10)
	m.Preview = remoteLimit(f.redact(m.Preview), 32<<10)
	m.Tool, m.Path = f.redact(m.Tool), f.redact(m.Path)
	return m
}

func (f *fullscreen) remotePrompt() *remote.Pending {
	switch p := f.panel.(type) {
	case *approvalPanel:
		run := p.run
		// Don't offer a button to approve an incomplete diff or command.
		preview, summary := f.redact(run.Preview), f.redact(run.Summary)
		large := len(preview) > 128<<10 || len(summary) > 16<<10
		r := &remote.Pending{ID: f.rc.id(), Title: f.redact(p.question()), Tool: f.redact(run.Name),
			Summary: remoteLimit(summary, 16<<10), Preview: remoteLimit(preview, 128<<10),
			Agent: f.redact(run.Agent), AgentID: run.AgentID, Tainted: run.Tainted, LocalOnly: large}
		for _, path := range run.Outside {
			r.Outside = append(r.Outside, f.redact(path))
		}
		return r
	case *askPanel:
		r := &remote.Pending{ID: f.rc.id(), Title: "Debbie has a question"}
		for _, q := range p.qs {
			question := remote.Question{Title: f.redact(q.Text), Multi: q.Multi}
			for _, opt := range q.Options {
				label := opt.Label
				if opt.Description != "" {
					label += " — " + opt.Description
				}
				question.Options = append(question.Options, f.redact(label))
			}
			r.Questions = append(r.Questions, question)
		}
		return r
	}
	return nil
}
