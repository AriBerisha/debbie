package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"debbie/internal/tools"
)

// State contains only what can be shown on the other device. In particular,
// there are no editor drafts, private config, terminal panels or provider requests.
// Once published, the messages and pending request are immutable.
type State struct {
	*Navigation
	Session        uint64             `json:"session"`
	Agent          int                `json:"agent,omitempty"`
	AgentTruncated bool               `json:"agentTruncated,omitempty"`
	Models         *ModelList         `json:"models,omitempty"`
	NewModels      *ModelList         `json:"newModels,omitempty"`
	Scope          *tools.SharedFiles `json:"-"`
	Project        string             `json:"project"`
	Folder         string             `json:"folder"`
	Window         int                `json:"window"`
	Tuning         *Tuning            `json:"tuning,omitempty"`
	Workspace      string             `json:"workspace"`
	Model          string             `json:"model"`
	Provider       string             `json:"provider"`
	Mode           string             `json:"mode"`
	Effort         string             `json:"effort"`
	Web            string             `json:"web"`
	Usage          string             `json:"usage"`
	Activity       string             `json:"activity"`
	Turn           uint64             `json:"turn"`
	Files          bool               `json:"files"`
	Truncated      bool               `json:"truncated,omitempty"`
	Pending        *Pending           `json:"pending,omitempty"`
}

// Tuning is the selected conversation's controls. The ID guards against
// applying an old form after the local user changes model or settings.
type Tuning struct {
	ID        uint64   `json:"id"`
	Used      int      `json:"used"`
	Limit     int      `json:"limit"`
	Windows   []int    `json:"windows"`
	CompactAt int      `json:"compactAt"`
	Levels    []string `json:"levels"`
}

// Navigation is reused until a status or title changes. Only the selected
// session publishes its subagents and only the inspected agent sends text.
type Navigation struct {
	Sessions []SessionInfo `json:"sessions"`
	Agents   []AgentInfo   `json:"agents,omitempty"`
	Limit    int           `json:"limit"`
}

type SessionInfo struct {
	ID        uint64 `json:"id"`
	Title     string `json:"title"`
	Folder    string `json:"folder"`
	Model     string `json:"model"`
	Status    string `json:"status"`
	Terminal  bool   `json:"terminal,omitempty"`
	Workers   int    `json:"workers,omitempty"`
	CanSwitch bool   `json:"canSwitch,omitempty"`
}

type AgentInfo struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Started    int64  `json:"started,omitempty"`
	Calls      int    `json:"calls"`
	Status     string `json:"status"`
	Full       bool   `json:"full"`
	Background bool   `json:"background,omitempty"`
}

type ModelList struct {
	Loading bool     `json:"loading,omitempty"`
	Error   string   `json:"error,omitempty"`
	Names   []string `json:"names,omitempty"`
}

// A Message has a stable ID even while a reply is streaming or a tool
// changes from asking to running to done.
type Message struct {
	Agent   int    `json:"agent,omitempty"`
	ID      uint64 `json:"id"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Detail  string `json:"detail,omitempty"`
	Tool    string `json:"tool,omitempty"`
	Status  string `json:"status,omitempty"`
	Preview string `json:"preview,omitempty"`
	Output  string `json:"output,omitempty"`
	Path    string `json:"path,omitempty"`
}

type Pending struct {
	AgentID   int        `json:"agentId,omitempty"`
	ID        uint64     `json:"id"`
	Title     string     `json:"title"`
	Tool      string     `json:"tool,omitempty"`
	Summary   string     `json:"summary,omitempty"`
	Preview   string     `json:"preview,omitempty"`
	Agent     string     `json:"agent,omitempty"`
	Outside   []string   `json:"outside,omitempty"`
	Tainted   bool       `json:"tainted,omitempty"`
	LocalOnly bool       `json:"localOnly,omitempty"`
	Questions []Question `json:"questions,omitempty"`
}

type Question struct {
	Title   string   `json:"title"`
	Options []string `json:"options"`
	Multi   bool     `json:"multi,omitempty"`
}

type Answer struct {
	Selected []int  `json:"selected"`
	Text     string `json:"text"`
}

type Command struct {
	Name  string `json:"name"`
	About string `json:"about"`
}

type Action struct {
	Session     uint64   `json:"session"`
	Folder      string   `json:"folder"`
	Agent       int      `json:"agent"`
	Model       string   `json:"model"`
	Kind        string   `json:"kind"`
	ID          uint64   `json:"id"`
	Text        string   `json:"text"`
	Paths       []string `json:"paths"`
	Answers     []Answer `json:"answers"`
	Window      *int     `json:"window,omitempty"`
	AutoCompact *int     `json:"autoCompact,omitempty"`
	Effort      string   `json:"effort,omitempty"`
}

// Request transfers an action to the sole owner of the terminal state.
// Requests are never buffered or retried behind the user's back.
type Request struct {
	Action
	ctx     context.Context
	revoked <-chan struct{}
	reply   chan error
}

func (r Request) Live() bool {
	select {
	case <-r.revoked:
		return false
	case <-r.ctx.Done():
		return false
	default:
		return true
	}
}

func (r Request) Finish(err error) { r.reply <- err }

// An event contains the suffix that changed since this stream's last
// event. Reconnects and plain polling get a self-contained snapshot.
type frame struct {
	State
	Revision      uint64     `json:"revision"`
	Keep          int        `json:"keep"`
	Extend        bool       `json:"extend,omitempty"`
	Messages      []*Message `json:"messages"`
	AgentKeep     int        `json:"agentKeep"`
	AgentExtend   bool       `json:"agentExtend,omitempty"`
	AgentMessages []*Message `json:"agentMessages,omitempty"`
	KeepModels    bool       `json:"keepModels,omitempty"`
}

type feed struct {
	mu      sync.Mutex
	frame   frame
	changed chan struct{}
}

func (s *Server) Publish(state State, messages, agentMessages []*Message) {
	f := &s.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.frame.State == state && slices.Equal(f.frame.Messages, messages) && slices.Equal(f.frame.AgentMessages, agentMessages) {
		return
	}
	f.frame = frame{State: state, Revision: f.frame.Revision + 1, Messages: messages, AgentMessages: agentMessages}
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *feed) latest() (frame, <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.frame, f.changed
}

func (f *feed) poll(w http.ResponseWriter, r *http.Request) {
	next, _ := f.latest()
	if r.URL.Query().Get("since") == strconv.FormatUint(next.Revision, 10) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, next)
}

// A renderer can keep the identical prefix and append to the first
// changed reply. Never edit the full snapshot: another stream or a poll
// can be reading the same slice at the same time.
func changes(before, after []*Message) (keep int, extend bool, tail []*Message) {
	for keep < len(before) && keep < len(after) && before[keep] == after[keep] {
		keep++
	}
	tail = after[keep:]
	if keep < len(before) && len(tail) > 0 {
		old, m := before[keep], tail[0]
		if m.Kind == "assistant" && m.ID == old.ID && len(old.Text) > 0 && strings.HasPrefix(m.Text, old.Text) {
			partial := *m
			partial.Text = m.Text[len(old.Text):]
			tail = slices.Clone(tail)
			tail[0] = &partial
			extend = true
		}
	}
	return keep, extend, tail
}

func (f *feed) stream(w http.ResponseWriter, r *http.Request, g *grant) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	heartbeat := time.NewTicker(12 * time.Second)
	defer heartbeat.Stop()
	var previous frame
	for {
		next, changed := f.latest()
		select {
		case <-g.done:
			return
		default:
		}
		full := next
		next.Keep, next.Extend, next.Messages = changes(previous.Messages, full.Messages)
		next.AgentKeep, next.AgentExtend, next.AgentMessages = changes(previous.AgentMessages, full.AgentMessages)
		if previous.Session != 0 && previous.Session == next.Session {
			if previous.Navigation == next.Navigation {
				next.Navigation = nil
			}
			if previous.Tuning == next.Tuning {
				next.Tuning = nil
			}
			if previous.Models == next.Models && previous.NewModels == next.NewModels {
				next.KeepModels = true
				next.Models, next.NewModels = nil, nil
			}
		}
		previous = full
		data, err := json.Marshal(next)
		if err != nil {
			return
		}
		rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil || rc.Flush() != nil {
			return
		}
	wait:
		for {
			select {
			case <-r.Context().Done():
				return
			case <-g.done:
				return
			case <-changed:
				break wait
			case <-heartbeat.C:
				rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
				if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil || rc.Flush() != nil {
					return
				}
			}
		}
	}
}
