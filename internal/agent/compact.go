package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"debbie/internal/effort"
	"debbie/internal/prompt"
	"debbie/internal/provider"
)

// Compaction (SPEC §7): when the conversation nears the context window, or
// the user asks with /compact, the model summarizes it, and the summary
// replaces it. The approach follows Qwen Code's compression service.

const (
	// DefaultAutoCompact is the context size, in tokens, at which the UI
	// compacts the conversation unless the config says otherwise.
	DefaultAutoCompact = 180_000

	compactMaxOutput = 32_000 // the most a summary may take, its drafting and any thinking included
	compactMargin    = 1_024  // room left for the estimate being off
	charsPerToken    = 4      // the rough size of a token, for estimates, until the provider's counts say otherwise
	minCharsPerToken = 1.5    // the bounds of what they may say
	maxCharsPerToken = 6.0
	slimKeep         = 1_500 // characters kept at each end of a long tool result
	compactRounds    = 3     // rounds of calls a turn lets pass after compacting, or after failing to
	compactTries     = 2     // failed compactions after which a turn stops trying

	// A turn compacted while it runs keeps its latest rounds of calls word
	// for word, beside the summary: as many as fit in a share of the size
	// that set the compaction off, so the model goes on from what it just
	// read instead of reading it again.
	tailShare = 5      // one part in this many
	tailMax   = 40_000 // tokens, at most

	// thoughtKeep is how much of a reply's reasoning, from its end, the
	// summarizer gets to read when the provider doesn't keep reasoning in
	// the conversation: where a model that thinks reaches its conclusions.
	thoughtKeep = 2_000
)

// ErrNothingToCompact is returned for a conversation too short to compact.
var ErrNothingToCompact = errors.New("there is nothing to compact yet")

// ErrNotSmaller is returned when the summary came out no smaller than the
// conversation it would replace, which then stays (Qwen Code's inflation
// guard).
var ErrNotSmaller = errors.New("the summary wasn't smaller than the conversation, so the conversation stays as it is")

// CompactResult describes a compaction.
type CompactResult struct {
	Before, After int // the conversation's estimated size, in tokens
	Messages      int // how many messages the summary replaced
	// Parts is how many requests the summary took: more than one for a
	// conversation too long to read in one (summaryInParts).
	Parts int
	// Trimmed, when not empty, says why there is no summary: the model gave
	// none, and the output of older tool calls was left out instead (trim).
	Trimmed string
}

// imageTokens is about what an image costs a vision model: a screenshot of
// 1280 by 800 pixels is a thousand to two thousand tokens.
const imageTokens = 1500

// EstimateTokens guesses the size of messages in tokens, from their length.
func EstimateTokens(msgs []provider.Message) int { return estimate(msgs, true) }

// Size guesses the size of the conversation in tokens as the session's
// provider gets it: without the reasoning, if it doesn't take that back.
// The guess follows the provider's own counts (observe).
func (s *Session) Size() int {
	s.mu.Lock()
	history, p := s.history, s.provider
	s.mu.Unlock()
	return s.tokens(history, keepsReasoning(p))
}

// estimate guesses the size of messages in tokens; reasoning says whether
// the replies' reasoning counts, which a provider that doesn't take it
// back never sees again.
func estimate(msgs []provider.Message, reasoning bool) int {
	return countChars(msgs, reasoning) / charsPerToken
}

// countChars is the size of messages in characters, an image counted as
// the characters of the tokens it costs.
func countChars(msgs []provider.Message, reasoning bool) int {
	chars := 0
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Kind == provider.PartReasoning && !reasoning {
				continue
			}
			chars += len(p.Text)
			if p.ToolCall != nil {
				chars += len(p.ToolCall.Name) + len(p.ToolCall.Args)
			}
			if p.ToolResult != nil {
				chars += len(p.ToolResult.Content) + len(p.ToolResult.Images)*imageTokens*charsPerToken
			}
		}
	}
	return chars
}

// requestChars is the size of a request in characters: its system prompt,
// its tools and its messages.
func requestChars(req provider.Request, reasoning bool) int {
	n := len(req.System) + countChars(req.Messages, reasoning)
	for _, t := range req.Tools {
		n += len(t.Name) + len(t.Description) + len(t.Schema)
	}
	return n
}

// observe learns how many characters make a token for the session's
// model, from a request's size and the tokens the provider counted for
// it. Four is only the usual guess: code, JSON and text in other languages
// take more tokens, and a guess that ran low left a full conversation too
// big for the request that summarizes it.
func (s *Session) observe(chars, tokens int) {
	if chars < 2_000 || tokens <= 0 {
		return // too small to tell
	}
	r := max(minCharsPerToken, min(maxCharsPerToken, float64(chars)/float64(tokens)))
	s.mu.Lock()
	s.tokenRatio = r
	s.mu.Unlock()
}

// ratio is how many characters make a token, as last observed.
func (s *Session) ratio() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokenRatio == 0 {
		return charsPerToken
	}
	return s.tokenRatio
}

// tokens guesses the size of messages in tokens at the session's ratio.
func (s *Session) tokens(msgs []provider.Message, reasoning bool) int {
	return int(float64(countChars(msgs, reasoning)) / s.ratio())
}

// AutoCompactAt is the context size, in tokens, at which a conversation is
// compacted: threshold, but at most 85% of a known context window, so the
// summary still fits. 0 means never.
func AutoCompactAt(threshold, contextWindow int) int {
	if threshold <= 0 {
		return 0
	}
	if contextWindow > 0 {
		return min(threshold, contextWindow*85/100)
	}
	return threshold
}

// RecommendedAutoCompact is the context size at which to compact a
// conversation with a model whose context window is window: 80% of it,
// which leaves the rest for the summary and for an estimate that runs low;
// 70% of a window under 32k, where the summary takes a bigger share. An
// unknown window gets the usual size.
func RecommendedAutoCompact(window int) int {
	if window <= 0 {
		return DefaultAutoCompact
	}
	share := 80
	if window < 32_768 {
		share = 70
	}
	n := window * share / 100
	if n >= 10_000 {
		n = (n + 500) / 1000 * 1000 // round thousands, as the labels show them
	}
	return max(n, 1000)
}

// Compact asks the model to summarize the conversation and replaces the
// conversation with the summary. focus, if not empty, tells it what to
// keep in particular. contextWindow, when known, limits what is sent:
// long tool results are shortened if the conversation wouldn't fit with
// room for the summary. progress, if not nil, learns the summary's length
// as it arrives. The conversation stays as it was if anything fails.
func (s *Session) Compact(ctx context.Context, focus string, contextWindow int, progress func(chars int)) (CompactResult, error) {
	compacted, res, err := s.compactMessages(ctx, s.History(), focus, contextWindow, progress)
	if err != nil {
		return res, err
	}
	s.setHistory(compacted, true)
	s.afterCompact(res)
	return res, nil
}

// afterCompact has the model told again what the notes said, which went
// with the conversation; one that was only trimmed still has them.
func (s *Session) afterCompact(res CompactResult) {
	if res.Trimmed != "" {
		return
	}
	s.mu.Lock()
	s.told = told{}
	s.mu.Unlock()
}

// compactMessages returns what replaces history: the model's summary of
// it, or, when the model gives none, history with the output of its older
// tool calls left out (trim). A conversation too long for one request is
// summarized in parts (summaryInParts).
func (s *Session) compactMessages(ctx context.Context, history []provider.Message, focus string, contextWindow int, progress func(chars int)) ([]provider.Message, CompactResult, error) {
	if len(history) < 2 {
		return nil, CompactResult{}, ErrNothingToCompact
	}
	p, _ := s.request(nil)
	// Reasoning the provider never gets back takes no room in the request:
	// counted, it left a long conversation of a model that thinks a lot
	// with next to no room for its summary.
	keeps := keepsReasoning(p)
	before := s.tokens(history, keeps)
	res := CompactResult{Before: before, After: before, Messages: len(history), Parts: 1}

	summary, err := s.summary(ctx, history, focus, contextWindow, progress)
	var short *noSummary
	if limit, over := provider.ContextOverflow(err); over && ctx.Err() == nil {
		// The request didn't fit: the conversation is bigger than the guess
		// at its size. It goes in parts that do.
		window := contextWindow
		if limit > 0 && (window == 0 || limit < window) {
			window = limit
		}
		if window == 0 {
			window = before * 3 / 4
		}
		summary, res.Parts, err = s.summaryInParts(ctx, history, focus, window, progress)
	} else if errors.As(err, &short) && contextWindow > 0 && before > partsFrom {
		// A long conversation, read in smaller parts, may give the model
		// less to lose its way in.
		if sum, n, perr := s.summaryInParts(ctx, history, focus, min(contextWindow, before*2/3), progress); perr == nil {
			summary, res.Parts, err = sum, n, nil
		} else if ctx.Err() != nil {
			err = perr
		}
	}
	if err != nil {
		_, over := provider.ContextOverflow(err)
		if ctx.Err() == nil && (errors.As(err, &short) || over) {
			// No summary to be had: the conversation still shrinks, by the
			// output of older calls, which the model can make again.
			if cut := trim(history); cut != nil {
				if after := s.tokens(cut, keeps); after <= before*3/4 {
					res.After, res.Trimmed = after, err.Error()
					return cut, res, nil
				}
			}
		}
		return nil, res, err
	}
	compacted := []provider.Message{
		provider.TextMessage(provider.RoleUser, prompt.CompactedSummary(summary)),
		provider.TextMessage(provider.RoleAssistant, prompt.CompactionAck()),
	}
	if after := s.tokens(compacted, true); after >= before {
		return nil, res, ErrNotSmaller
	} else {
		res.After = after
	}
	return compacted, res, nil
}

// partsFrom is the size, in tokens, from which a conversation the model
// gave no summary of is tried again in parts: below it, one request held
// little enough already.
const partsFrom = 24_000

// noSummary is a reply that holds no summary: the model declined, ran out
// of room, or wrote none.
type noSummary struct{ why string }

func (e *noSummary) Error() string { return e.why }

// summary asks the model to summarize msgs in one request, and once more
// if the reply holds none: without the drafting, and without thinking
// where the provider can turn that off. Long tool results are shortened
// first when the conversation wouldn't fit in contextWindow with room for
// the summary.
func (s *Session) summary(ctx context.Context, history []provider.Message, focus string, contextWindow int, progress func(chars int)) (string, error) {
	p, _ := s.request(nil)
	keeps := keepsReasoning(p)
	over := func(msgs []provider.Message) bool {
		return contextWindow > 0 && s.tokens(msgs, keeps)+compactMaxOutput+compactMargin > contextWindow
	}
	msgs := history
	if !cachesPrefix(p) {
		// What the model concluded is in its reasoning, which the summarizer
		// may not see: a provider that doesn't keep reasoning never sends it,
		// and one that does may send only the current turn's, which the
		// request for the summary ends. Without it the summarizer would have
		// to work everything out again from the tool results, in one pass.
		msgs = withThoughts(history)
	}
	if keeps && over(msgs) {
		msgs = history // the reasoning itself may go along, so the excerpts go first
	}
	if over(msgs) {
		msgs = slim(msgs)
	}
	if over(msgs) {
		msgs = slim(history)
	}
	maxOut := compactMaxOutput
	if contextWindow > 0 {
		used := s.tokens(msgs, keeps) + int(float64(s.compactOverhead(focus))/s.ratio())
		maxOut = max(1, min(compactMaxOutput, contextWindow-used-compactMargin))
	}
	return s.askForSummary(ctx, msgs, prompt.CompressionRequest(focus), maxOut, false, progress)
}

// askForSummary asks for the summary of msgs, the request as the last
// message, and once more, without the drafting and the thinking, when the
// reply holds none. plain sends the summarizer's own system prompt and no
// tools even to a provider with a prefix cache.
func (s *Session) askForSummary(ctx context.Context, msgs []provider.Message, request string, maxOut int, plain bool, progress func(chars int)) (string, error) {
	summary, stop, err := s.summarize(ctx, msgs, request, maxOut, false, plain, progress)
	if err == nil && summary == "" && stop != provider.StopRefusal {
		// A long conversation can fill the reply with the drafting, or the
		// thinking, before the summary starts; asked again, the model
		// writes the summary alone.
		summary, stop, err = s.summarize(ctx, msgs, request+"\n\n"+prompt.CompressionRetry(), maxOut, true, plain, progress)
	}
	switch {
	case err != nil:
		return "", err
	case summary != "":
		return summary, nil
	case stop == provider.StopRefusal:
		return "", &noSummary{"the model declined to summarize the conversation"}
	case stop == provider.StopMaxTokens:
		return "", &noSummary{fmt.Sprintf("the model's reply reached its output limit (%d tokens) before the summary, twice", maxOut)}
	}
	return "", &noSummary{"the model returned no summary, twice"}
}

// summaryInParts summarizes a conversation too long for one request: it
// is written out as a transcript, in parts that fit window with room for
// the summary, and the model summarizes them in order, each time with the
// summary of the parts before. It returns the summary and how many
// requests it took.
func (s *Session) summaryInParts(ctx context.Context, history []provider.Message, focus string, window int, progress func(chars int)) (string, int, error) {
	maxOut := min(compactMaxOutput, window/4)
	ratio := s.ratio()
	// Each part's request holds the instructions, the summary so far (at
	// most the output limit) and the part.
	room := window - maxOut - int(float64(len(prompt.Compression())+len(prompt.CompressionRequest(focus))+1_000)/ratio) - maxOut - compactMargin
	if room < 2_000 {
		return "", 0, fmt.Errorf("the context (%d tokens) is too small to summarize the conversation in parts", window)
	}
	parts := splitTranscript(transcript(history), int(float64(room)*ratio))
	summary := ""
	for i, part := range parts {
		msgs := []provider.Message{provider.TextMessage(provider.RoleUser, prompt.CompressionPart(i+1, len(parts), summary, part))}
		next, err := s.askForSummary(ctx, msgs, prompt.CompressionRequest(focus), maxOut, true, progress)
		if err != nil {
			return "", i + 1, err
		}
		summary = next
	}
	return summary, len(parts), nil
}

// transcript writes a conversation out as text, entry by entry: what the
// user wrote, what the model wrote and the end of its reasoning, the calls
// it made and what they returned.
func transcript(msgs []provider.Message) []string {
	names := map[string]string{} // call ID → tool
	var out []string
	for _, m := range msgs {
		for _, p := range m.Parts {
			switch {
			case p.ToolCall != nil:
				names[p.ToolCall.ID] = p.ToolCall.Name
				out = append(out, fmt.Sprintf("[The agent called %s with %s]", p.ToolCall.Name, p.ToolCall.Args))
			case p.ToolResult != nil:
				r := p.ToolResult
				what := "returned"
				if r.IsError {
					what = "failed"
				}
				text := fmt.Sprintf("[%s %s:]\n%s", orName(names[r.CallID]), what, r.Content)
				if len(r.Images) > 0 {
					text += fmt.Sprintf("\n[%d image(s), left out]", len(r.Images))
				}
				out = append(out, text)
			case p.Kind == provider.PartReasoning:
				// the end of it comes with the reply's text (thoughtEnd)
			case strings.TrimSpace(p.Text) == "":
			case m.Role == provider.RoleUser:
				out = append(out, "[The user:]\n"+p.Text)
			default:
				out = append(out, "[The agent:]\n"+p.Text)
			}
		}
		if thought := thoughtEnd(m); thought != "" {
			out = append(out, "[The end of the agent's reasoning:]\n"+thought)
		}
	}
	return out
}

func orName(tool string) string {
	if tool == "" {
		return "a call"
	}
	return tool
}

// splitTranscript puts a transcript's entries into parts of at most size
// characters, in order; an entry too long for a part of its own keeps its
// start and end.
func splitTranscript(entries []string, size int) []string {
	var parts []string
	var b strings.Builder
	for _, e := range entries {
		if len(e) > size/2 {
			keep := size / 5
			head, tail := runeStart(e, keep), runeStart(e, len(e)-keep)
			e = fmt.Sprintf("%s\n[… %d characters left out for the summary …]\n%s", e[:head], tail-head, e[tail:])
		}
		if b.Len() > 0 && b.Len()+len(e)+2 > size {
			parts = append(parts, b.String())
			b.Reset()
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(e)
	}
	if b.Len() > 0 {
		parts = append(parts, b.String())
	}
	return parts
}

// trim returns history with the output of its tool calls left out, all
// but the latest rounds', and the reasoning of all but the latest
// replies dropped: what a conversation shrinks by when the model gives no
// summary. What the user wrote, what the model wrote and the calls it made
// stay, so it can make a call again; the last trimKeep messages stay as
// they are. nil when there is nothing to leave out.
func trim(history []provider.Message) []provider.Message {
	keepFrom := max(0, len(history)-trimKeep)
	out := make([]provider.Message, len(history))
	cut := false
	for i, m := range history {
		out[i] = m
		if i >= keepFrom {
			continue
		}
		var parts []provider.Part
		for _, p := range m.Parts {
			switch {
			case p.Kind == provider.PartReasoning:
				cut = true
				continue // the end of the agent's reasoning at the time is in its text, or gone with it
			case p.ToolResult != nil && (len(p.ToolResult.Content) > 2*trimHead || len(p.ToolResult.Images) > 0):
				r := *p.ToolResult
				head := runeStart(r.Content, min(len(r.Content), trimHead))
				r.Content = r.Content[:head] + "\n" + prompt.CompressionTrimmed(len(r.Content)-head)
				r.Images = nil
				p.ToolResult = &r
				cut = true
			}
			parts = append(parts, p)
		}
		if len(parts) == 0 {
			parts = []provider.Part{{Kind: provider.PartText, Text: "…"}}
		}
		out[i].Parts = parts
	}
	if !cut {
		return nil
	}
	return out
}

const (
	trimKeep = 6   // messages at the end that trim leaves as they are
	trimHead = 400 // characters of an output trim keeps
)

// withThoughts returns msgs with the end of each reply's reasoning as text
// at the start of the reply, for the summarizer to read whatever the
// provider does with the reasoning itself, which stays. A reply without
// reasoning stays as it is, and so does reasoning that is a provider's own
// block.
func withThoughts(msgs []provider.Message) []provider.Message {
	out := make([]provider.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m
		if text := thoughtEnd(m); text != "" {
			excerpt := provider.Part{Kind: provider.PartText, Text: prompt.CompressionThought(text) + "\n\n"}
			out[i].Parts = append([]provider.Part{excerpt}, m.Parts...)
		}
	}
	return out
}

// thoughtEnd is the end of a reply's reasoning, where a model that thinks
// reaches its conclusions: its last thoughtKeep characters, "" when the
// message has none that is plain text.
func thoughtEnd(m provider.Message) string {
	if m.Role != provider.RoleAssistant {
		return ""
	}
	var thought strings.Builder
	for _, p := range m.Parts {
		if p.Kind == provider.PartReasoning && p.Opaque == nil {
			thought.WriteString(p.Text)
		}
	}
	text := strings.TrimSpace(thought.String())
	if len(text) > thoughtKeep {
		text = "… " + text[runeStart(text, len(text)-thoughtKeep):]
	}
	return text
}

// compactOverhead is the size, in characters, of what a summary request
// carries besides the conversation.
func (s *Session) compactOverhead(focus string) int {
	n := len(prompt.Compression()) + len(prompt.CompressionRequest(focus))
	p, req := s.request(nil)
	if cachesPrefix(p) {
		n += len(req.System)
		for _, t := range req.Tools {
			n += len(t.Name) + len(t.Description) + len(t.Schema)
		}
	}
	return n
}

// cachesPrefix reports whether a side request should repeat the
// conversation's prefix, for the provider's prompt cache.
func cachesPrefix(p provider.Provider) bool {
	c, ok := p.(provider.PrefixCacher)
	return ok && c.CachesPrefix()
}

// CompactWatcher is a Host that shows a compaction made while a turn runs.
type CompactWatcher interface {
	// CompactStart says one started; Compacted always follows it.
	CompactStart()
	Compacted(res CompactResult, err error)
}

// SetAutoCompact says at what context size, in tokens, a turn under way
// compacts the conversation (0 never), and the context window's size.
func (s *Session) SetAutoCompact(at, contextWindow int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.compactAt, s.compactWindow = at, contextWindow
}

// compactIfFull compacts the conversation between rounds of calls when the
// next request would come near the limit: a long turn would otherwise run
// out of context before it ends.
//
// The summary covers the whole conversation. The turn's latest rounds of
// calls go with the message that tells the model to carry on, word for
// word (see recentRounds): the last one, which it hasn't seen the results
// of, with what came along, such as a message from the user or an agent's
// report, and as many before it as fit. That way nothing it is about to
// act on depends on a summary, and it doesn't start by reading again what
// it had just read.
//
// A failure leaves the conversation as it is: the next request may still
// fit. It is tried once more, some rounds later.
func (t *turn) compactIfFull(ctx context.Context, r reply) {
	s := t.s
	s.mu.Lock()
	at, window, p := s.compactAt, s.compactWindow, s.provider
	s.mu.Unlock()
	n := len(t.msgs)
	if at <= 0 || t.compactFails >= compactTries || n < 4 {
		return
	}
	// A limit so low that the system prompt and a round or two reach it
	// shouldn't cost a summary every round.
	if t.compactWait > 0 {
		t.compactWait--
		return
	}
	used := s.tokens(t.msgs, keepsReasoning(p))
	if r.usage != nil {
		// What the last reply's real count carries on, and the results it
		// didn't include.
		used = r.carried + s.tokens(t.msgs[n-1:], true)
	}
	if used < at {
		return
	}
	w, _ := t.host.(CompactWatcher)
	if w != nil {
		w.CompactStart()
	}
	compacted, res, err := s.compactMessages(ctx, t.msgs, "", window, nil)
	if err != nil {
		t.compactFails++
		t.compactWait = compactRounds
		if w != nil {
			w.Compacted(res, err)
		}
		return
	}
	s.afterCompact(res)
	t.compactWait = compactRounds
	// What it read went with the conversation: reading it again is no stall.
	t.stall = 0
	clear(t.seen)
	if res.Trimmed != "" {
		// No summary: the conversation went on as it was, less the output of
		// older calls, its latest rounds as they were.
		t.msgs = compacted
		s.setHistory(t.msgs, true)
		if w != nil {
			w.Compacted(res, nil)
		}
		return
	}
	tail := t.msgs[recentRounds(t.msgs, min(at/tailShare, tailMax)):]
	carryOn := s.userMessage(prompt.CompressionContinue(rounds(tail)))
	carryOn.Parts[0].Hidden = true // the user wrote none of it
	t.msgs = append(compacted, carryOn)
	s.setHistory(t.msgs, true)
	res.After = s.tokens(t.msgs, true)
	if w != nil {
		w.Compacted(res, nil)
	}
}

// recentRounds returns where the latest rounds of calls start in msgs, the
// conversation of a turn that just got a round's results: as many whole
// rounds, a reply with calls and the results of them, as take at most
// budget tokens written out, and the last one whatever it takes.
func recentRounds(msgs []provider.Message, budget int) int {
	from, size := len(msgs)-2, 0
	for i := len(msgs) - 2; i >= 1 && isRound(msgs[i], msgs[i+1]); i -= 2 {
		size += estimate(msgs[i:i+2], false)
		if size > budget && i < len(msgs)-2 {
			break
		}
		from = i
	}
	return from
}

// isRound reports whether two messages are a reply that made calls and the
// results of them.
func isRound(reply, results provider.Message) bool {
	if reply.Role != provider.RoleAssistant || results.Role != provider.RoleUser {
		return false
	}
	called, answered := false, false
	for _, p := range reply.Parts {
		called = called || p.ToolCall != nil
	}
	for _, p := range results.Parts {
		answered = answered || p.ToolResult != nil
	}
	return called && answered
}

// rounds writes out rounds of calls, each a reply and its results, as text.
func rounds(msgs []provider.Message) string {
	var b strings.Builder
	n := len(msgs) / 2
	for i := 0; i+1 < len(msgs); i += 2 {
		if n > 1 {
			fmt.Fprintf(&b, "Round %d of %d:\n", i/2+1, n)
		}
		b.WriteString(lastRound(msgs[i], msgs[i+1]) + "\n\n")
	}
	return strings.TrimSpace(b.String())
}

// lastRound writes out a reply and the results of its calls as text.
func lastRound(reply, results provider.Message) string {
	byCall := map[string]*provider.ToolResult{}
	for _, p := range results.Parts {
		if p.ToolResult != nil {
			byCall[p.ToolResult.CallID] = p.ToolResult
		}
	}
	var b strings.Builder
	// What it concluded before it made the calls: a model that reads its
	// earlier reasoning would otherwise go on without it.
	if thought := thoughtEnd(reply); thought != "" {
		b.WriteString("Your reasoning ended:\n" + thought + "\n\n")
	}
	if text := strings.TrimSpace(reply.Text()); text != "" {
		b.WriteString("You wrote:\n" + text + "\n\n")
	}
	for _, p := range reply.Parts {
		c := p.ToolCall
		if c == nil {
			continue
		}
		fmt.Fprintf(&b, "You called %s with %s, and got:\n", c.Name, c.Args)
		if r := byCall[c.ID]; r != nil {
			if r.IsError {
				b.WriteString("Error: ")
			}
			b.WriteString(r.Content + "\n")
			if len(r.Images) > 0 {
				b.WriteString("[An image came with it, which was left out; read or take it again if you need it.]\n")
			}
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// summarize asks the model once for the summary of msgs, the request as
// the last message, and returns what follows its drafting, and why the
// reply ended. The reasoning effort is low where the session sets one, or
// the server says which levels it takes: a summary needs no deep thought,
// and on a model that thinks, thinking shares the output limit with the
// summary. A retry turns thinking off where the provider can.
//
// A provider with a prefix cache gets the conversation's own system prompt,
// tools and effort, and the instructions in the message: the summary then
// reads the whole conversation from the cache, which is far cheaper. Only a
// retry lowers the effort there, since that costs the cache. plain sends
// the summarizer's own system prompt and no tools all the same.
//
// A model that writes the summary in its reasoning, and nothing after it,
// still gave one: it is taken from there.
func (s *Session) summarize(ctx context.Context, msgs []provider.Message, request string, maxOut int, retry, plain bool, progress func(chars int)) (string, provider.StopReason, error) {
	p, req := s.request(nil)
	cached := cachesPrefix(p) && !plain
	if cached {
		request = prompt.CompressionInline() + "\n\n" + request
	} else {
		req.System, req.Tools = prompt.Compression(), nil
	}
	req.Messages = append(msgs[:len(msgs):len(msgs)], provider.TextMessage(provider.RoleUser, request))
	req.MaxTokens = maxOut
	switch {
	case retry && thinkingSwitch(p):
		req.Effort = effort.None
	case cached && !retry, req.Effort == effort.None:
	case req.Effort != effort.Default:
		req.Effort = effort.AtMost(req.Effort, effort.Low)
	case thinkingSwitch(p):
		req.Effort = effort.Low // rather than the server's default, which may be the most
	}
	stream, err := provider.StreamRetry(ctx, p, req, nil)
	if err != nil {
		return "", "", err
	}
	defer stream.Close()
	var text, thought strings.Builder
	stop := provider.StopEnd
	var usage *provider.Usage
	defer func() {
		s.spent(p, usage)
		if usage != nil {
			s.observe(requestChars(req, true), usage.Input)
		}
	}()
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", "", err
		}
		switch e := ev.(type) {
		case provider.TextDelta:
			text.WriteString(e.Text)
		case provider.ReasoningDelta:
			thought.WriteString(e.Text)
		case provider.Usage:
			usage = &e
		case provider.Done:
			stop = e.StopReason
		}
		if progress != nil {
			progress(text.Len() + thought.Len())
		}
	}
	summary := stripAnalysis(text.String())
	if summary == "" && stop == provider.StopEnd {
		summary = snapshotIn(thought.String())
	}
	switch {
	case stop == provider.StopToolUse, stop == provider.StopMaxTokens, stop == provider.StopFiltered:
		summary = "" // cut short, or it went on working: no summary to replace a conversation with
	case cached && !strings.Contains(summary, "<state_snapshot>"):
		summary = "" // with its tools at hand, it answered something else
	}
	return summary, stop, nil
}

// thinkingSwitch reports whether a provider says which reasoning-effort
// levels its model takes, and so takes none, or the least there is, for a
// request that shouldn't think: llama-server's chat templates, Claude.
func thinkingSwitch(p provider.Provider) bool {
	l, ok := p.(interface{ EffortLevels() []effort.Level })
	return ok && len(l.EffortLevels()) > 0
}

// snapshotIn finds a complete summary in a reply's reasoning: from its
// last <state_snapshot> to the end of it.
func snapshotIn(thought string) string {
	i := strings.LastIndex(thought, "<state_snapshot>")
	if i < 0 {
		return ""
	}
	j := strings.Index(thought[i:], "</state_snapshot>")
	if j < 0 {
		return ""
	}
	return strings.TrimSpace(thought[i : i+j+len("</state_snapshot>")])
}

var (
	analysisBlock    = regexp.MustCompile(`(?s)<analysis>.*?</analysis>\s*`)
	analysisUnclosed = regexp.MustCompile(`(?s)<analysis>.*$`)
)

// stripAnalysis removes the summarizer's drafting: its <analysis> blocks,
// and one left open when it ran out of room.
func stripAnalysis(s string) string {
	s = analysisBlock.ReplaceAllString(s, "")
	s = analysisUnclosed.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// slim shortens long tool results, keeping their start and end, so a
// conversation near the end of the context window fits in the request for
// its summary.
func slim(msgs []provider.Message) []provider.Message {
	out := make([]provider.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m
		copied := false // the message's parts are still the conversation's
		for j, p := range m.Parts {
			if p.ToolResult == nil || len(p.ToolResult.Content) <= 4*slimKeep {
				continue
			}
			if !copied {
				out[i].Parts = append([]provider.Part(nil), m.Parts...)
				copied = true
			}
			c := p.ToolResult.Content
			head, tail := runeStart(c, slimKeep), runeStart(c, len(c)-slimKeep)
			short := *p.ToolResult
			short.Content = fmt.Sprintf("%s\n[… %d characters left out for the summary …]\n%s", c[:head], tail-head, c[tail:])
			out[i].Parts[j].ToolResult = &short
		}
	}
	return out
}

// runeStart moves i back to the start of the character it falls in.
func runeStart(s string, i int) int {
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}
