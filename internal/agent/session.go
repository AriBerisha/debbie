// Package agent runs conversations with a model: the agent loop of SPEC §7.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"debbie/internal/config"
	"debbie/internal/effort"
	"debbie/internal/prompt"
	"debbie/internal/provider"
	"debbie/internal/tools"
)

// Limits of the agent loop (SPEC §7).
const (
	// DefaultMaxTurns is how many model requests one message may lead to:
	// 0, no limit (changed 2026-12-13). Long tasks ran into the old 100 and
	// stopped; the loop guards below end a turn that is really stuck, and
	// Ctrl+C any other. max_turns in the config sets a limit.
	DefaultMaxTurns = 0
	maxFailures     = 3 // invalid calls of one kind in a row
	maxRepeats      = 3 // identical calls, or texts, in a row; one more stops the turn

	// A turn whose rounds of calls only repeat reads it already made, this
	// many in a row, is told to act or report; at stallStop it ends, and the
	// user decides. Reading something new isn't a stall: it may be the task.
	stallNudge = 20
	stallStop  = 30

	// A reply that comes to nothing (it kept repeating itself, thought past
	// thinkCeiling, or ended without an answer or a call) is thrown away and
	// asked for again, with a note and little thinking. After this many in a
	// row the turn stops.
	replyRetries = 2
	// thinkCeiling is the most reasoning one reply may hold, in characters:
	// about 32,000 tokens, well over what a reply that went on to act was
	// seen to think. Nothing else ends a thought that runs away on a server
	// without an output limit, short of its context window.
	thinkCeiling = 32_000 * charsPerToken
)

// Session is one conversation with a provider.
type Session struct {
	// mu guards what the user may change, or read, while a turn or a side
	// question runs on another goroutine: switch the provider, the mode or
	// the effort.
	mu        sync.Mutex
	provider  provider.Provider
	system    string
	maxTokens int
	effort    effort.Level
	budget    int // tokens of reasoning per reply; 0 leaves it to the server
	history   []provider.Message
	mode      string
	web       string // the web access mode (SPEC §19)
	tainted   bool   // web content is in the conversation (SPEC §19.5)

	tools    *tools.Registry // nil for a plain chat
	env      *tools.Env
	allowed  map[string]bool // what the user allowed for the session, by session key
	maxTurns int
	redact   func(string) string
	recorder Recorder // keeps the conversation as it changes; nil for none
	ledger   *Ledger  // adds up what the session spends; nil for none

	interjections []string // the user's messages for the turn under way; guarded by mu

	compactAt, compactWindow int // when a turn under way compacts; guarded by mu
	// tokenRatio is how many characters make a token, as the provider
	// counts them (observe); 0 until it has. Guarded by mu.
	tokenRatio float64

	vision    func() bool   // whether the model sees images; nil says yes
	agentNote func() string // says what agents run on; nil for no note
	told      told          // guarded by mu

	noStall   bool     // this session may read as long as it needs: a subagent
	reports   []string // what background agents reported, for the model; guarded by mu
	held      int      // how many of them a turn of their own failed to send; guarded by mu
	reportGen int      // the conversation background agents report to; guarded by mu
}

// told is what the hidden notes in the conversation last told the model
// (userMessage).
type told struct {
	agents        string // what agents run on
	ultraworkflow bool   // that it is on
}

// Interject passes a message from the user to the turn under way, which
// gets it with its next tool results. One the turn ends without is still
// pending (see takeInterjections).
func (s *Session) Interject(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interjections = append(s.interjections, text)
}

// takeInterjections returns the pending messages from the user and
// forgets them.
func (s *Session) takeInterjections() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.interjections
	s.interjections = nil
	return out
}

// userNote is how a message the user sent while the model worked reaches
// it.
func userNote(text string) string {
	return "[A message from the user, sent while you were working: " + text + "]"
}

// report keeps what a background agent reported until the model can read
// it, unless the conversation it belongs to is gone. It says whether it
// kept it.
func (s *Session) report(gen int, text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.reportGen {
		return false
	}
	s.reports = append(s.reports, text)
	return true
}

// takeReports returns what background agents reported and forgets it.
func (s *Session) takeReports() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.reports
	s.reports, s.held = nil, 0
	return out
}

// PendingReports says how many reports of background agents wait for a
// turn of their own (SendReports). One that such a turn failed to send
// waits for the next turn to end instead, or the next report.
func (s *Session) PendingReports() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reports) - s.held
}

// generation is the conversation background agents started now report to.
func (s *Session) generation() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reportGen
}

// forgetReports ends the conversation background agents report to.
func (s *Session) forgetReports() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reportGen++
	s.reports, s.held = nil, 0
}

// New starts a conversation. maxTokens limits each reply; 0 leaves the
// limit to the server. Without SetTools it is a plain chat.
func New(p provider.Provider, system string, maxTokens int) *Session {
	return &Session{
		provider:  p,
		system:    system,
		maxTokens: maxTokens,
		mode:      config.ApprovalDefault,
		allowed:   map[string]bool{},
		maxTurns:  DefaultMaxTurns,
		redact:    func(s string) string { return s },
	}
}

// SetProvider switches the model the session talks to. The conversation
// carries on.
func (s *Session) SetProvider(p provider.Provider) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.provider = p
}

// SetSystem replaces the system prompt.
func (s *Session) SetSystem(system string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.system = system
}

// SetMaxTokens changes the limit on each reply; 0 leaves it to the server.
func (s *Session) SetMaxTokens(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxTokens = n
}

// SetTools gives the model tools to call.
func (s *Session) SetTools(r *tools.Registry, env *tools.Env) { s.tools, s.env = r, env }

// Tools returns the session's tools, nil for a plain chat.
func (s *Session) Tools() *tools.Registry { return s.tools }

// Mode returns the approval mode (SPEC §9).
func (s *Session) Mode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode
}

// SetMode changes the approval mode. Confirming yolo is the caller's job.
func (s *Session) SetMode(mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mode = mode
}

// Web returns the web access mode (SPEC §19): config.WebOff, WebSafe or
// WebYolo.
func (s *Session) Web() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.web == "" {
		return config.WebOff
	}
	return s.web
}

// SetWeb changes the web access mode. Confirming yolo, and the tools that
// come and go with web access, are the caller's job.
func (s *Session) SetWeb(mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.web = mode
}

// Tainted reports whether web content is in the conversation (SPEC
// §19.5): then, in SAFE web mode, changes and commands ask in every
// approval mode. Reset clears it.
func (s *Session) Tainted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tainted
}

// Taint notes that what a web page or an MCP server wrote is in the
// conversation.
func (s *Session) Taint() {
	s.mu.Lock()
	s.tainted = true
	s.mu.Unlock()
	if s.recorder != nil {
		s.recorder.Taint()
	}
}

// taintAsks reports whether web content in the conversation makes a call
// of this kind ask.
func (s *Session) taintAsks(k tools.Kind) bool {
	return (k == tools.Edit || k == tools.Execute) && s.Web() == config.WebSafe && s.Tainted()
}

// SetMaxTurns changes how many model requests one message may lead to; 0
// sets no limit.
func (s *Session) SetMaxTurns(n int) { s.maxTurns = n }

// SetRedactor sets the function that removes secrets from tool output.
func (s *Session) SetRedactor(redact func(string) string) { s.redact = redact }

// Effort returns the reasoning effort requests ask for.
func (s *Session) Effort() effort.Level {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effort
}

// SetEffort changes the reasoning effort for the rest of the session.
func (s *Session) SetEffort(l effort.Level) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.effort = l
}

// ReasoningBudget returns the tokens of reasoning requests allow per
// reply; 0 leaves it to the server.
func (s *Session) ReasoningBudget() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.budget
}

// SetReasoningBudget caps the reasoning per reply for the rest of the
// session; 0 leaves it to the server.
func (s *Session) SetReasoningBudget(tokens int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.budget = tokens
}

// Recorder keeps the conversation as it changes, to resume it later
// (sessions.Recorder, SPEC §12).
type Recorder interface {
	// Record learns the history after a change: replaced is false when it
	// only grew since the last call, true when it was started over.
	Record(history []provider.Message, replaced bool)
	// Taint notes that web content joined the conversation.
	Taint()
}

// SetRecorder sets what keeps the conversation as it changes.
func (s *Session) SetRecorder(r Recorder) { s.recorder = r }

// Resume replaces the conversation with a saved one, which is already
// recorded; web content in it taints the session as it did then.
func (s *Session) Resume(history []provider.Message, tainted bool) {
	s.mu.Lock()
	s.history, s.tainted, s.told = history, tainted, told{}
	for _, m := range history {
		for _, p := range m.Parts {
			if !p.Hidden {
				continue
			}
			switch strings.TrimSpace(p.Text) {
			case prompt.UltraWorkflow():
				s.told.ultraworkflow = true
			case prompt.UltraWorkflowOff():
				s.told.ultraworkflow = false
			}
		}
	}
	s.mu.Unlock()
	s.forgetReports()
}

// Reset forgets the conversation, and with it any web content. What the
// user allowed for the session stays allowed.
func (s *Session) Reset() {
	s.setHistory(nil, true)
	s.mu.Lock()
	s.tainted, s.told = false, told{}
	s.mu.Unlock()
	s.forgetReports()
}

// History returns the conversation so far. The messages are never changed
// in place, so the slice stays as it is.
func (s *Session) History() []provider.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.history
}

// setHistory changes the conversation and records it: replaced is false
// when msgs only adds to it.
func (s *Session) setHistory(msgs []provider.Message, replaced bool) {
	s.mu.Lock()
	s.history = msgs
	s.mu.Unlock()
	s.record(msgs, replaced)
}

func (s *Session) record(msgs []provider.Message, replaced bool) {
	if s.recorder != nil {
		s.recorder.Record(msgs, replaced)
	}
}

// request continues the conversation with msgs: the provider to send it
// to, with the session's system prompt, its tools as the mode allows them,
// and its effort.
func (s *Session) request(msgs []provider.Message) (provider.Provider, provider.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req := provider.Request{System: s.system, Messages: msgs, MaxTokens: s.maxTokens, Effort: s.effort, ReasoningBudget: s.budget}
	if s.tools != nil {
		switch s.mode {
		case config.ApprovalPlan:
			req.System += "\n\n" + prompt.PlanMode()
			req.Tools = s.tools.Specs(tools.Read)
		case config.ApprovalEditor:
			req.System += "\n\n" + prompt.EditorMode()
			req.Tools = s.tools.Specs(tools.Read, tools.Edit)
		default:
			req.Tools = s.tools.Specs()
		}
	}
	return s.provider, req
}

// userMessage is the user's text as a message, with hidden notes for what
// changed since the model last heard: what agents run on, and ultraworkflow
// going on or off. The notes join the conversation instead of the system
// prompt: changing that would throw away the prompt cache and, on the newest
// Claude models, earlier thinking.
func (s *Session) userMessage(text string) provider.Message {
	msg := provider.TextMessage(provider.RoleUser, text)
	note := func(n string) {
		msg.Parts = append(msg.Parts, provider.Part{Kind: provider.PartText, Text: "\n\n" + n, Hidden: true})
	}
	// It may read the config, so not under the lock.
	agents := ""
	if s.agentNote != nil {
		agents = s.agentNote()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	hasTask := false
	if s.tools != nil {
		_, hasTask = s.tools.Lookup("task")
	}
	if hasTask && agents != s.told.agents {
		s.told.agents = agents
		note(agents)
	}
	if on := s.effort == effort.UltraWorkflow && hasTask; on != s.told.ultraworkflow {
		s.told.ultraworkflow = on
		if on {
			note(prompt.UltraWorkflow())
		} else {
			note(prompt.UltraWorkflowOff())
		}
	}
	return msg
}

// SetAgentNote sets what says, in a note to the model, what its agents run
// on; the model hears it again when it changes.
func (s *Session) SetAgentNote(note func() string) { s.agentNote = note }

// SetVision sets what says whether the model sees images.
func (s *Session) SetVision(vision func() bool) { s.vision = vision }

// What bounds the images a conversation carries, each request repeating them.
// Claude's API takes 100 images per request on models with 200k of context,
// more on others, and 128 MB per request, base64 included, of which this
// makes about 85.
const (
	maxConversationImages     = 100
	maxConversationImageBytes = 64 << 20
)

// refuseImages says why images a tool returned can't go to the model, "" when
// they can.
func (t *turn) refuseImages(images []provider.Image) string {
	if v := t.s.vision; v != nil && !v() {
		return "This model can't see images, so the image wasn't sent. Say so rather than guessing what it shows."
	}
	count, total := len(images), 0
	for _, img := range images {
		total += len(img.Data)
	}
	for _, m := range t.msgs {
		for _, p := range m.Parts {
			if p.ToolResult != nil {
				count += len(p.ToolResult.Images)
				for _, img := range p.ToolResult.Images {
					total += len(img.Data)
				}
			}
		}
	}
	if count > maxConversationImages || total > maxConversationImageBytes {
		return "The conversation already carries as many images as a request can take, so this one wasn't sent. The user can free them with /compact."
	}
	return ""
}

// Available reports whether tools of a kind may run in the current mode:
// plan mode only reads, and editor mode runs no commands.
func (s *Session) Available(k tools.Kind) bool {
	switch s.Mode() {
	case config.ApprovalPlan:
		return k == tools.Read
	case config.ApprovalEditor:
		return k != tools.Execute
	}
	return true
}

// Result describes one turn.
type Result struct {
	Text      string // the last reply's text
	Reasoning string
	Usage     *provider.Usage // of the last request; nil when the server reported none
	// Context is the size of the conversation, in tokens, as the next
	// request sends it, by the last reply's count: less than Usage adds up
	// to when the reply thought and the provider doesn't take reasoning
	// back. 0 when the server reported none.
	Context    int
	StopReason provider.StopReason
	StopDetail string // more about the stop, such as why a model refused
	Steps      int    // requests sent
	Stopped    string // why the agent ended the turn early, if it did
}

// errRepeating ends a reply that keeps repeating itself, errOverthinking
// one whose reasoning passed thinkCeiling.
var (
	errRepeating    = errors.New("the reply keeps repeating itself")
	errOverthinking = errors.New("the reply's reasoning ran past the limit")
)

// Send runs one turn: it sends the user's message, shows the reply through
// host, runs the tool calls the reply makes and sends back their results,
// until a reply makes no calls. Everything the model said and did joins the
// history, even when the turn broke off, by cancellation or an error, so
// the user can ask the model to continue; the error is returned with the
// result. A turn that failed before the model said anything leaves the
// history unchanged, so the user can simply send the message again.
func (s *Session) Send(ctx context.Context, text string, host Host) (Result, error) {
	res, _, err := s.send(ctx, text, host)
	return res, err
}

// SendReports runs a turn with what background agents reported as the
// message. If the turn fails before the model says anything, the reports
// wait for the next one.
func (s *Session) SendReports(ctx context.Context, host Host) (Result, error) {
	gen, reports := s.generation(), s.takeReports()
	if len(reports) == 0 {
		return Result{}, nil
	}
	res, kept, err := s.send(ctx, strings.Join(reports, "\n\n"), host)
	if !kept {
		s.mu.Lock()
		if gen == s.reportGen {
			s.reports = append(reports, s.reports...)
			s.held = len(s.reports)
		}
		s.mu.Unlock()
	}
	return res, err
}

// send is Send, and says whether the message was kept in the history.
func (s *Session) send(ctx context.Context, text string, host Host) (res Result, kept bool, err error) {
	s.mu.Lock()
	before := s.told
	s.mu.Unlock()
	t := &turn{s: s, host: host, msgs: append(slices.Clip(s.History()), s.userMessage(text))}
	res, err = t.run(ctx)
	// A message interrupted before the model said anything stays: what the
	// user sends next, such as "continue", makes no sense without it. After
	// an error the user sends it again.
	kept = t.produced || ctx.Err() != nil
	if kept {
		s.setHistory(t.msgs, false)
	}
	s.mu.Lock()
	if kept {
		s.held = 0
	} else {
		s.told = before // the notes went with the message
	}
	s.mu.Unlock()
	return res, kept, err
}

// turn is the state of one Send.
type turn struct {
	s        *Session
	host     Host
	msgs     []provider.Message
	produced bool // the model has said or done something

	lastCall    string // the previous call, as callKey
	callRepeats int
	lastText    string // the previous reply's text and calls, when it made calls
	textRepeats int
	failKind    string // the kind of the previous invalid calls
	failures    int
	notes       []string // loop warnings to send with the next tool results
	stall       int      // rounds of calls in a row that only repeated reads
	acted       atomic.Bool
	seen        map[string]bool // the calls made since the turn last changed something, by callKey
	newGround   bool            // the round under way makes a call that isn't in seen

	retries int  // replies in a row that came to nothing
	easy    bool // the next request thinks little: the last reply came to nothing

	compactFails int // compactions that failed in this turn
	compactWait  int // rounds of calls before it may compact again
}

func (t *turn) run(ctx context.Context) (Result, error) {
	var res Result
	for step := 1; ; step++ {
		if t.s.maxTurns > 0 && step > t.s.maxTurns {
			res.Stopped = fmt.Sprintf("the message led to %d model requests, the limit (max_turns in the config). "+
				"Nothing is lost: send \"continue\" to carry on", t.s.maxTurns)
			return res, nil
		}
		r, err := t.reply(ctx)
		res.Steps = step
		res.Text, res.Reasoning, res.StopReason, res.StopDetail = r.text, r.reasoning, r.stop, r.detail
		if r.usage != nil {
			res.Usage, res.Context = r.usage, r.carried
		}
		if r.stop == provider.StopRefusal && err == nil {
			// What a refused reply wrote isn't an answer, and none of its
			// calls may run: it stays out of the conversation.
			return res, nil
		}
		if w := wasted(r, err); w != nil {
			if err := ctx.Err(); err != nil {
				return res, err // the user's interruption came first
			}
			// It stays out of the conversation, where it would only lead the
			// model the same way again, and the model is asked once more.
			if t.retries == replyRetries {
				res.Stopped = fmt.Sprintf("%s, %d times in a row", w.stopped, t.retries+1)
				return res, nil
			}
			t.retries++
			t.askAgain(w)
			continue
		}
		t.retries, t.easy = 0, false
		if err != nil {
			r.calls = nil // calls without results would break the next request
			t.add(r)
			return res, err
		}
		t.add(r)
		if len(r.calls) == 0 {
			return res, nil
		}
		stop := t.checkText(r.text, r.calls)
		results, stop := t.runCalls(ctx, r.calls, stop)
		if notes := t.s.takeInterjections(); len(notes) > 0 {
			last := results.Parts[len(results.Parts)-1].ToolResult
			for _, n := range notes {
				last.Content += "\n\n" + userNote(n)
			}
			t.stall = 0 // the user just spoke
		}
		if reports := t.s.takeReports(); len(reports) > 0 {
			last := results.Parts[len(results.Parts)-1].ToolResult
			for _, r := range reports {
				last.Content += "\n\n" + r
			}
		}
		t.msgs = append(t.msgs, results)
		t.s.record(t.msgs, false) // saved as it goes, should the program end mid-turn
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if stop != "" {
			res.Stopped = stop
			return res, nil
		}
		t.compactIfFull(ctx, r)
		if err := ctx.Err(); err != nil {
			return res, err
		}
	}
}

// reply is one response of the model.
type reply struct {
	text, reasoning string
	// parts is what it thought, said and called, in the order it did:
	// providers such as Anthropic want their blocks back that way, thinking
	// blocks unchanged (SPEC §4.4). A call's part points into calls.
	parts []provider.Part
	calls []provider.ToolCall // complete ones only
	usage *provider.Usage
	// carried is what the conversation takes in the next request, in
	// tokens, by usage (see carried); 0 without usage.
	carried int
	stop    provider.StopReason
	detail  string
}

// add appends a reply to the turn's messages, if it says or does anything.
// Only the calls left in r.calls go with it: one taken out has no result.
func (t *turn) add(r reply) {
	if r.text == "" && len(r.calls) == 0 {
		return
	}
	keep := map[*provider.ToolCall]bool{}
	for i := range r.calls {
		keep[&r.calls[i]] = true
	}
	msg := provider.Message{Role: provider.RoleAssistant}
	for _, p := range r.parts {
		if p.Kind != provider.PartToolCall || keep[p.ToolCall] {
			msg.Parts = append(msg.Parts, p)
		}
	}
	t.msgs = append(t.msgs, msg)
	t.produced = true
	t.s.record(t.msgs, false)
}

// reply streams one response to the host and collects it.
func (t *turn) reply(ctx context.Context) (reply, error) {
	s := t.s
	t.host.ReplyStart()
	defer t.host.ReplyEnd()
	p, req := s.request(t.msgs)
	if t.easy && req.Effort != effort.Default {
		req.Effort = effort.AtMost(req.Effort, effort.Low)
	}
	stream, err := provider.StreamRetry(ctx, p, req, func(r provider.Retrying) { t.host.Event(r) })
	if err != nil {
		return reply{}, err
	}
	defer stream.Close()

	var r reply
	defer func() { s.spent(p, r.usage) }()
	var text, reasoning strings.Builder
	var calls []provider.ToolCall
	index := map[string]int{} // call ID → position in calls
	ended := map[string]bool{}
	var chant chantDetector
	// The parts in order: text and reasoning as they run, and for a call
	// its position in calls (Text unused), resolved once the reply is in.
	type piece struct {
		part provider.Part
		call int // -1 for none
	}
	var pieces []piece
	var run strings.Builder
	runKind := provider.PartKind(-1)
	flush := func() {
		if runKind >= 0 && run.Len() > 0 {
			pieces = append(pieces, piece{part: provider.Part{Kind: runKind, Text: run.String()}, call: -1})
		}
		run.Reset()
		runKind = -1
	}
	grow := func(kind provider.PartKind, s string) {
		if runKind != kind {
			flush()
			runKind = kind
		}
		run.WriteString(s)
	}
	finish := func() {
		flush()
		r.text, r.reasoning = text.String(), reasoning.String()
		at := map[int]int{} // position in calls → in r.calls
		for i, c := range calls {
			if ended[c.ID] {
				at[i] = len(r.calls)
				r.calls = append(r.calls, c)
			}
		}
		assignIDs(r.calls, t.msgs)
		for _, pc := range pieces {
			if pc.call < 0 {
				r.parts = append(r.parts, pc.part)
			} else if j, ok := at[pc.call]; ok {
				r.parts = append(r.parts, provider.Part{Kind: provider.PartToolCall, ToolCall: &r.calls[j]})
			}
		}
		if r.usage != nil {
			r.carried = carried(p, r)
			s.observe(requestChars(req, keepsReasoning(p)), r.usage.Input)
		}
	}
	for {
		ev, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			finish()
			return r, err
		}
		t.host.Event(ev)
		switch e := ev.(type) {
		case provider.TextDelta:
			text.WriteString(e.Text)
			grow(provider.PartText, e.Text)
			if chant.text(e.Text) {
				finish()
				return r, errRepeating
			}
		case provider.TextEnd:
			flush()
		case provider.ReasoningDelta:
			reasoning.WriteString(e.Text)
			grow(provider.PartReasoning, e.Text)
			if chant.reasoning(e.Text) {
				finish()
				return r, errRepeating
			}
			if reasoning.Len() > thinkCeiling {
				finish()
				return r, errOverthinking
			}
		case provider.Note:
			// Its thinking block comes next, with the note's text in it.
			grow(provider.PartReasoning, e.Text)
			if chant.reasoning(e.Text) {
				finish()
				return r, errRepeating
			}
		case provider.ReasoningEnd:
			thought := ""
			if runKind == provider.PartReasoning {
				thought = run.String()
				run.Reset()
				runKind = -1
			}
			flush()
			pieces = append(pieces, piece{part: provider.Part{Kind: provider.PartReasoning, Text: thought, Opaque: e.Opaque}, call: -1})
		case provider.ToolCallStart:
			flush()
			index[e.ID] = len(calls)
			pieces = append(pieces, piece{call: len(calls)})
			calls = append(calls, provider.ToolCall{ID: e.ID, Name: e.Name})
		case provider.ToolCallArgsDelta:
			if i, ok := index[e.ID]; ok {
				calls[i].Args = append(calls[i].Args, e.Args...)
			}
		case provider.ToolCallEnd:
			ended[e.ID] = true
		case provider.Usage:
			r.usage = &e
		case provider.Done:
			r.stop, r.detail = e.StopReason, e.Detail
		}
	}
}

// carried is the size, in tokens, of the conversation as the next request
// sends it, by the count a reply came with: what its request held and what
// the reply added, less its reasoning when the provider doesn't take that
// back. Counting the reasoning made one long thought look like a full
// conversation, which was then compacted for nothing.
func carried(p provider.Provider, r reply) int {
	out := r.usage.Output
	if !keepsReasoning(p) && r.reasoning != "" {
		rest := len(r.text)
		for _, c := range r.calls {
			rest += len(c.Name) + len(c.Args)
		}
		out = int(int64(out) * int64(rest) / int64(rest+len(r.reasoning)))
	}
	return r.usage.Input + out
}

// keepsReasoning reports whether a reply's reasoning goes back to the
// provider with later requests; one that doesn't say keeps it.
func keepsReasoning(p provider.Provider) bool {
	k, ok := p.(provider.ReasoningKeeper)
	return !ok || k.KeepsReasoning()
}

// waste is a reply that came to nothing, in a way worth asking again.
type waste struct {
	what, extra string // for the note to the model (prompt.ReplyAgain)
	shown       string // what the user is told
	stopped     string // why the turn stops, if it keeps happening
}

// wasted says whether a reply came to nothing: it was cut for repeating
// itself or for thinking without end, or it ended by itself without an
// answer or a complete call, as a model does after a long thought, or when
// the output limit falls in its thinking.
func wasted(r reply, err error) *waste {
	switch {
	case errors.Is(err, errRepeating):
		return &waste{
			what:    "kept repeating the same text",
			shown:   "The reply kept repeating itself",
			stopped: "the model's reply kept repeating the same text",
		}
	case errors.Is(err, errOverthinking):
		return &waste{
			what:    fmt.Sprintf("thought for more than %d tokens without an answer or a tool call", thinkCeiling/charsPerToken),
			shown:   "The reply thought for too long without acting",
			stopped: "the model thought past what one reply may hold without answering",
		}
	case err != nil, r.text != "", len(r.calls) > 0:
		return nil
	case r.stop == provider.StopMaxTokens:
		return &waste{
			what:    "reached the output limit before it gave an answer or completed a tool call",
			extra:   "If you were writing a large file, write it in smaller pieces.",
			shown:   "The reply reached the output limit before it did anything",
			stopped: "the reply reached the output token limit before an answer or a tool call",
		}
	case r.stop == provider.StopEnd, r.stop == provider.StopToolUse, r.stop == "":
		return &waste{
			what:    "ended without an answer or a tool call",
			extra:   "If the task is finished, say so in a sentence or two.",
			shown:   "The reply ended without an answer or a tool call",
			stopped: "the model's reply ended without an answer or a tool call",
		}
	}
	return nil
}

// RetryWatcher is a Host that shows a reply being asked for again.
type RetryWatcher interface {
	// ReplyAgain says the last reply came to nothing, why, and that the
	// model is asked again: this is retry attempt of of.
	ReplyAgain(why string, attempt, of int)
}

// askAgain tells the model its reply was thrown away, and why, and has the
// next request think little: what made a thought run away or go in circles
// does it again at the same effort.
func (t *turn) askAgain(w *waste) {
	t.easy = true
	t.tell(prompt.ReplyAgain(w.what, w.extra))
	if rw, ok := t.host.(RetryWatcher); ok {
		rw.ReplyAgain(w.shown, t.retries, replyRetries)
	}
}

// tell adds a note from the program to the end of the conversation, which
// is a message of the user's or a round's results: with the last result, as
// the loop warnings go, or else hidden after the user's text. The messages
// the session holds aren't changed.
func (t *turn) tell(note string) {
	msgs := slices.Clone(t.msgs)
	last := &msgs[len(msgs)-1]
	last.Parts = slices.Clone(last.Parts)
	told := false
	for i := len(last.Parts) - 1; i >= 0 && !told; i-- {
		if r := last.Parts[i].ToolResult; r != nil {
			with := *r
			with.Content += "\n\n" + note
			last.Parts[i].ToolResult, told = &with, true
		}
	}
	if !told {
		last.Parts = append(last.Parts, provider.Part{Kind: provider.PartText, Text: "\n\n" + note, Hidden: true})
	}
	t.msgs = msgs
}

// assignIDs gives calls without an ID, or with one a call in msgs has, a
// new one: results are matched to calls by ID.
func assignIDs(calls []provider.ToolCall, msgs []provider.Message) {
	used := map[string]bool{}
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.ToolCall != nil {
				used[p.ToolCall.ID] = true
			}
		}
	}
	for i := range calls {
		for n := len(used); calls[i].ID == "" || used[calls[i].ID]; n++ {
			calls[i].ID = fmt.Sprintf("call_%d", n)
		}
		used[calls[i].ID] = true
	}
}

// checkText watches for a model that says the same thing before the same
// round of calls, over and over. It returns a reason to stop the turn on
// the fourth time. The same words before different calls are no loop: a
// model of few words says "Let me check." before every file it reads.
func (t *turn) checkText(text string, calls []provider.ToolCall) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	for _, c := range calls {
		text += "\x00" + c.Name + "\x00" + string(c.Args)
	}
	if text == t.lastText {
		t.textRepeats++
	} else {
		t.lastText, t.textRepeats = text, 1
	}
	switch {
	case t.textRepeats > maxRepeats:
		return fmt.Sprintf("the model wrote the same text and made the same calls %d times in a row", t.textRepeats)
	case t.textRepeats == maxRepeats:
		t.notes = append(t.notes, fmt.Sprintf("[Note: you have written the same text and made the same calls %d times in a row. "+
			"You may be stuck in a loop: step back and try a different approach. Repeating it once more stops this turn.]", maxRepeats))
	}
	return ""
}

// checkStall watches for a model that goes in circles: round after round
// of calls that only read, each one a call it already made since it last
// changed something. It tells it to act or report, and if that changes
// nothing it ends the turn, for the user to decide. A round that reads
// something new starts the count over, as one that acts does: reading may
// be the whole task, and a long one. It returns stop, or the reason.
func (t *turn) checkStall(stop string) string {
	fresh := t.newGround
	t.newGround = false
	if t.s.noStall {
		return stop
	}
	if t.acted.Swap(false) {
		t.stall = 0
		clear(t.seen) // what it read may have changed
		return stop
	}
	if fresh {
		t.stall = 0
		return stop
	}
	t.stall++
	switch {
	case t.stall >= stallStop && stop == "":
		return fmt.Sprintf("%d rounds of tool calls in a row that only repeated reads made before, without changing anything. Send \"continue\" to let it go on, or say what you want instead", t.stall)
	case t.stall == stallNudge:
		t.notes = append(t.notes, fmt.Sprintf("[Note: for %d rounds in a row your tool calls only repeated reads you had already made, without changing anything. "+
			"You have what they return: act on it, or end your turn by telling the user what you found and what you need from them. %d more rounds like this stop the turn.]", stallNudge, stallStop-stallNudge))
	}
	return stop
}

// outcome is what a tool call gives the model.
type outcome struct {
	content string
	isErr   bool
	images  []provider.Image
}

// runCalls runs a reply's tool calls in order and returns their results.
// Consecutive task calls run together, their subagents side by side (see
// runTogether). Every call gets a result, also those that don't run
// because the turn stops; stop is the reason, if it does.
func (t *turn) runCalls(ctx context.Context, calls []provider.ToolCall, stop string) (provider.Message, string) {
	msg := provider.Message{Role: provider.RoleUser}
	out := make([]outcome, len(calls))
	for i := 0; i < len(calls); {
		n := 1
		for calls[i].Name == "task" && i+n < len(calls) && calls[i+n].Name == "task" {
			n++
		}
		switch {
		case ctx.Err() != nil:
			out[i], n = outcome{content: "Not run: the user cancelled the turn.", isErr: true}, 1
		case stop != "":
			out[i], n = outcome{content: "Not run: the turn was stopped.", isErr: true}, 1
		case n > 1:
			stop = t.runTogether(ctx, calls[i:i+n], out[i:i+n])
		default:
			out[i], stop = t.runCall(ctx, calls[i])
		}
		i += n
	}
	stop = t.checkStall(stop)
	for i, c := range calls {
		msg.Parts = append(msg.Parts, provider.Part{Kind: provider.PartToolResult,
			ToolResult: &provider.ToolResult{CallID: c.ID, Content: out[i].content, IsError: out[i].isErr, Images: out[i].images}})
	}
	if len(t.notes) > 0 {
		last := msg.Parts[len(msg.Parts)-1].ToolResult
		last.Content += "\n\n" + strings.Join(t.notes, "\n")
		t.notes = nil
	}
	return msg, stop
}

var failureNames = map[string]string{
	"unknown": "unknown tool",
	"blocked": "tool not available in this mode",
	"json":    "arguments that aren't valid JSON",
	"params":  "wrong parameters",
}

// runCall runs one tool call: it checks that the tool exists and the
// arguments fit, watches for loops, asks for approval, runs it and returns
// what the model gets back.
func (t *turn) runCall(ctx context.Context, c provider.ToolCall) (outcome, string) {
	p, content, isErr, stop := t.prepare(ctx, c)
	if p == nil {
		return outcome{content: content, isErr: isErr}, stop
	}
	t.host.ToolStart(p.run)
	return t.exec(ctx, p, nil), ""
}

// runTogether runs consecutive task calls at once: each is checked, and
// approved if need be, in order; then their subagents work side by side,
// as many at a time as the task tool lets run (subagents.max_parallel),
// the others waiting for a slot. hostMu keeps the calls' own reports to
// the host one at a time.
func (t *turn) runTogether(ctx context.Context, calls []provider.ToolCall, out []outcome) (stop string) {
	ready := make([]*prepared, len(calls))
	for i, c := range calls {
		if stop != "" || ctx.Err() != nil {
			out[i] = outcome{content: "Not run: the turn was stopped.", isErr: true}
			continue
		}
		ready[i], out[i].content, out[i].isErr, stop = t.prepare(ctx, c)
	}
	// They show in the model's order, before any starts.
	for _, p := range ready {
		if p != nil {
			t.host.ToolStart(p.run)
		}
	}
	var wg sync.WaitGroup
	var hostMu sync.Mutex
	for i, p := range ready {
		if p != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out[i] = t.exec(ctx, p, &hostMu)
			}()
		}
	}
	wg.Wait()
	return stop
}

// prepared is a call that passed its checks and was approved, ready to run.
type prepared struct {
	call *tools.Call
	run  *ToolRun
}

// prepare checks a call, watches for loops and asks for approval. A call
// that won't run returns nil, with what the model gets back instead.
func (t *turn) prepare(ctx context.Context, c provider.ToolCall) (p *prepared, content string, isErr bool, stop string) {
	s := t.s
	run := &ToolRun{Name: c.Name, Summary: fallbackSummary(c)}
	invalid := func(kind, msg string) (*prepared, string, bool, string) {
		run.Status, run.Error = RunFailed, msg
		t.host.ToolEnd(run)
		if kind == t.failKind {
			t.failures++
		} else {
			t.failKind, t.failures = kind, 1
		}
		if t.failures >= maxFailures {
			return nil, msg, true, fmt.Sprintf("the model made %d invalid tool calls in a row (%s)", t.failures, failureNames[kind])
		}
		return nil, msg, true, ""
	}
	var tool tools.Tool
	if s.tools != nil {
		tool, _ = s.tools.Lookup(c.Name)
	}
	if tool == nil {
		return invalid("unknown", fmt.Sprintf("There is no tool named %q. The tools are: %s.", c.Name, strings.Join(s.toolNames(), ", ")))
	}
	run.Name, run.Kind = tool.Name(), tool.Kind()
	if !s.Available(tool.Kind()) {
		if s.Mode() == config.ApprovalEditor {
			return invalid("blocked", fmt.Sprintf("%s is not available in editor mode, which reads and edits files but runs no commands. "+
				"Finish the edits, then tell the user what to run; the user runs it or switches modes.", tool.Name()))
		}
		return invalid("blocked", fmt.Sprintf("%s is not available in plan mode, which only reads and searches. "+
			"Finish investigating, then present your plan; the user switches modes to carry it out.", tool.Name()))
	}
	args, err := tools.ParseArgs(tool, c.Args)
	if err != nil {
		kind := "params"
		if ae := (*tools.ArgsError)(nil); errors.As(err, &ae) {
			kind = ae.Kind
		}
		return invalid(kind, fmt.Sprintf("Invalid arguments for %s: %v. Its parameters are %s.", tool.Name(), err, paramList(tool)))
	}
	t.failKind, t.failures = "", 0

	// The same call over and over (SPEC §7).
	key := callKey(tool.Name(), args)
	if key == t.lastCall {
		t.callRepeats++
	} else {
		t.lastCall, t.callRepeats = key, 1
	}
	if !t.seen[key] {
		if t.seen == nil {
			t.seen = map[string]bool{}
		}
		t.seen[key], t.newGround = true, true
	}
	if t.callRepeats > maxRepeats {
		msg := fmt.Sprintf("Not run: this is call number %d to %s in a row with identical arguments.", t.callRepeats, tool.Name())
		run.Status, run.Error = RunFailed, msg
		t.host.ToolEnd(run)
		return nil, msg, true, fmt.Sprintf("the model called %s with the same arguments %d times in a row", tool.Name(), t.callRepeats)
	}
	if t.callRepeats == maxRepeats {
		t.notes = append(t.notes, fmt.Sprintf("[Note: %s has now been called %d times in a row with identical arguments, so its result won't change. "+
			"Use the result you already have or try a different approach; one more identical call stops this turn.]", tool.Name(), maxRepeats))
	}

	call, err := tool.Prepare(ctx, s.env, args)
	if err != nil {
		run.Status, run.Error = RunFailed, s.redact(err.Error())
		t.host.ToolEnd(run)
		return nil, run.Error, true, ""
	}
	run.Summary, run.Preview, run.Outside = s.redact(call.Summary), s.redact(call.Preview), call.Outside
	if len(call.Outside) == 0 && call.File != "" {
		run.File = s.redact(call.File)
	}
	run.Question, run.SessionFor = call.Ask, call.SessionFor
	run.Tainted = call.Ask == "" && s.taintAsks(call.Kind)

	if s.needsApproval(call) {
		ans, err := t.host.Approve(ctx, run)
		switch {
		case err != nil:
			run.Status = RunCancelled
			t.host.ToolEnd(run)
			return nil, "Not run: the user didn't answer the approval prompt.", true, "the approval prompt got no answer"
		case !ans.Allow:
			run.Status = RunDenied
			t.host.ToolEnd(run)
			if note := strings.TrimSpace(ans.Note); note != "" {
				t.acted.Store(true) // the user just spoke
				return nil, "The user declined this call and said: " + note, true, ""
			}
			return nil, "The user declined this call.", true, "you declined a tool call"
		}
		run.Asked = true
		if ans.Session && call.SessionKey != "" {
			s.allowed[call.SessionKey] = true
		}
	}
	return &prepared{call: call, run: run}, "", false, ""
}

// exec runs a prepared call, which the host was told about, and returns
// what the model gets back. The call's Run finds the host and its run in
// its context (see callFrom). hostMu, when not nil, is held while the
// host is told how the call ended.
func (t *turn) exec(ctx context.Context, p *prepared, hostMu *sync.Mutex) outcome {
	var content string
	var isErr bool
	var images []provider.Image
	s, run := t.s, p.run
	if p.call.Kind != tools.Read && !p.call.OnlyLooks || run.Name == "task" || run.Name == "ask_user" {
		t.acted.Store(true)
	}
	start := time.Now()
	out, err := p.call.Run(withCall(ctx, t.host, run))
	if err == nil && len(out.Images) > 0 {
		if why := t.refuseImages(out.Images); why != "" {
			out, err = tools.Result{}, errors.New(why)
		}
	}
	run.Elapsed = time.Since(start)
	switch {
	case ctx.Err() != nil:
		run.Status = RunCancelled
		content = "Cancelled by the user."
		if strings.TrimSpace(out.Output) != "" {
			content += " Output so far:\n" + tools.Cap(s.redact(out.Output))
		}
		isErr = true
	case err != nil:
		run.Status, run.Error = RunFailed, s.redact(err.Error())
		content, isErr = run.Error, true
	default:
		run.Display, run.Warn = out.Display, out.Warn
		content = tools.Cap(s.redact(out.Output))
		images = out.Images
	}
	if out.Tainted {
		s.Taint()
	}
	run.Output = content
	if hostMu != nil {
		hostMu.Lock()
		defer hostMu.Unlock()
	}
	t.host.ToolEnd(run)
	return outcome{content, isErr, images}
}

// needsApproval applies the approval modes (SPEC §9). Paths outside the
// workspace are asked about in every mode but yolo (SPEC §3.5), unless
// the user allowed them for the session: all reads outside it at once,
// writes a folder at a time. A call with a question of its own, and
// changes and commands once web content taints the conversation, ask in
// every mode.
func (s *Session) needsApproval(c *tools.Call) bool {
	if c.SessionKey != "" && s.allowed[c.SessionKey] {
		return false
	}
	mode := s.Mode()
	if c.Ask != "" && !(c.YoloSkips && mode == config.ApprovalYolo) || s.taintAsks(c.Kind) {
		return true
	}
	if len(c.Outside) > 0 && mode != config.ApprovalYolo {
		return true
	}
	switch c.Kind {
	case tools.Edit:
		return mode == config.ApprovalDefault || mode == config.ApprovalPlan
	case tools.Execute:
		return mode != config.ApprovalYolo
	}
	return false
}

func (s *Session) toolNames() []string {
	if s.tools == nil {
		return nil
	}
	var names []string
	for _, name := range s.tools.Names() {
		if tool, _ := s.tools.Lookup(name); s.Available(tool.Kind()) {
			names = append(names, name)
		}
	}
	return names
}

// callKey identifies a call by tool and arguments; encoding/json sorts the
// keys of a map, so equal arguments give equal keys.
func callKey(name string, args tools.Args) string {
	b, _ := json.Marshal(args)
	return name + "\x00" + string(b)
}

// paramList describes a tool's parameters for an error message.
func paramList(tool tools.Tool) string {
	if _, ok := tool.(tools.Schemer); ok {
		return "in its schema"
	}
	var parts []string
	for _, p := range tool.Params() {
		s := p.Name + " (" + p.Type
		if p.Required {
			s += ", required"
		}
		parts = append(parts, s+")")
	}
	return strings.Join(parts, ", ")
}

// fallbackSummary describes a call that failed before its tool could.
func fallbackSummary(c provider.ToolCall) string {
	var args map[string]any
	json.Unmarshal(c.Args, &args)
	for _, k := range []string{"path", "file_path", "command", "pattern"} {
		if v, ok := args[k].(string); ok && v != "" {
			v, _, _ = strings.Cut(strings.TrimSpace(v), "\n")
			if utf8.RuneCountInString(v) > 80 {
				v = string([]rune(v)[:80]) + "…"
			}
			return c.Name + " " + v
		}
	}
	return c.Name
}
