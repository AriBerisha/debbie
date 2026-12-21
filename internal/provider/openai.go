package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"debbie/internal/app"
	"debbie/internal/config"
	"debbie/internal/effort"
	"debbie/internal/netguard"
	"debbie/internal/prompt"
)

// maxErrorBody bounds how much of an error response is read.
const maxErrorBody = 64 << 10

// OpenAI talks to an OpenAI-compatible Chat Completions endpoint, such as
// llama-server, vLLM, Ollama, LM Studio or Gemini (the openai adapter), or
// to OpenAI's own Responses API (the openai-responses adapter,
// responses.go), which its newest models need.
type OpenAI struct {
	name       string
	client     *http.Client
	baseURL    string // without a trailing slash
	model      string
	apiKey     string
	opts       config.ProviderOptions
	streamIdle time.Duration
	redactor   *config.Redactor
	responses  bool // speak the Responses API rather than Chat Completions

	mu           sync.Mutex     // guards what the server said, which a request may learn
	effortLevels []effort.Level // what the chat template supports; nil when unknown
	preserves    bool           // the server says the chat template keeps reasoning from the whole conversation
	router       bool           // llama-server's router mode: each model says for itself
	askedLevels  bool           // the router was asked about the model in use
	noSummary    bool           // the Responses API refused reasoning summaries
}

// NewOpenAI returns an adapter for provider p, called name in messages.
// apiKey may be empty, and so may p.Model until SetModel is called.
func NewOpenAI(name string, p *config.Provider, apiKey string) (*OpenAI, error) {
	ep, err := netguard.EndpointFromURL(p.BaseURL, p.TLSPinSHA256)
	if err != nil {
		return nil, fmt.Errorf("provider %s: %w", name, err)
	}
	client, err := netguard.NewClient(ep, netguard.Options{HeaderTimeout: p.HeaderTimeout(), ProviderName: name})
	if err != nil {
		return nil, fmt.Errorf("provider %s: %w", name, err)
	}
	return &OpenAI{
		name:       name,
		client:     client,
		baseURL:    strings.TrimRight(p.BaseURL, "/"),
		model:      p.Model,
		apiKey:     apiKey,
		opts:       p.Options,
		streamIdle: p.StreamIdle(),
		redactor:   config.NewRedactor(apiKey),
		responses:  p.Adapter == config.AdapterOpenAIResponses,
	}, nil
}

// Model returns the model that requests ask for.
func (o *OpenAI) Model() string { return o.model }

// Snapshot pins the current model and capabilities for a separate conversation.
// The transport and immutable configuration are safe to reuse across sessions.
func (o *OpenAI) Snapshot() *OpenAI {
	o.mu.Lock()
	defer o.mu.Unlock()
	return &OpenAI{
		name: o.name, client: o.client, baseURL: o.baseURL, model: o.model, apiKey: o.apiKey,
		opts: o.opts, streamIdle: o.streamIdle, redactor: o.redactor, responses: o.responses,
		effortLevels: o.effortLevels, preserves: o.preserves, router: o.router,
		askedLevels: o.askedLevels, noSummary: o.noSummary,
	}
}

// KeepsReasoning says whether a reply's reasoning goes back with the turn's
// later requests: the Responses API's reasoning items do, Chat Completions'
// reasoning as reasoningMode says.
func (o *OpenAI) KeepsReasoning() bool { return o.responses || o.reasoningMode() != reasoningNone }

// reasoningMode is which replies' reasoning a Chat Completions request
// sends back to the model.
type reasoningMode int

const (
	reasoningNone reasoningMode = iota
	// reasoningTurn sends that of the current turn: the steps after the last
	// message the user typed, which older chat templates render.
	reasoningTurn
	// reasoningAll sends that of the whole conversation, for a chat template
	// that keeps it: the model is trained to read what it thought before,
	// and without it works every step out again from the tool results.
	reasoningAll
)

// reasoningMode applies options.send_reasoning. Left out, the server
// decides: llama-server tests each chat template and says in /props whether
// it keeps reasoning from the whole conversation (supports_preserve_reasoning;
// Qwen3.8's does, "for the best out-of-the-box experience", says its model
// card). false sends none whatever the server says; true sends the current
// turn's when the server doesn't say.
func (o *OpenAI) reasoningMode() reasoningMode {
	o.mu.Lock()
	preserves := o.preserves
	o.mu.Unlock()
	switch set := o.opts.SendReasoning; {
	case set != nil && !*set:
		return reasoningNone
	case preserves:
		return reasoningAll
	case set != nil:
		return reasoningTurn
	}
	return reasoningNone
}

// ReasoningBack says, for the user, whether the model gets its earlier
// reasoning back, and why.
func (o *OpenAI) ReasoningBack() (sent bool, why string) {
	o.mu.Lock()
	preserves := o.preserves
	o.mu.Unlock()
	switch mode := o.reasoningMode(); {
	case o.responses:
		return true, "the Responses API keeps the model's reasoning"
	case mode == reasoningAll:
		return true, "the chat template keeps the model's earlier reasoning, so it is sent back (options.send_reasoning false turns that off)"
	case mode == reasoningTurn:
		return true, "the model's reasoning is sent back for the current turn (options.send_reasoning)"
	case preserves:
		return false, "the chat template keeps the model's earlier reasoning, but options.send_reasoning is false: it isn't sent back"
	}
	return false, "the server doesn't say its chat template keeps earlier reasoning, so it isn't sent back (options.send_reasoning true sends it)"
}

// learned records what a server said about the model in use.
func (o *OpenAI) learned(info ServerInfo) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.preserves = info.PreservesReasoning
}

// SetModel changes the model that requests ask for. A router's models each
// have their own levels and chat template, so they are asked about again.
func (o *OpenAI) SetModel(model string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.model = model
	if o.router {
		o.effortLevels, o.askedLevels, o.preserves = nil, false, false
	}
}

// SetEffortLevels records the reasoning-effort levels the model supports,
// weakest first, so requests fit their level to them (see ServerInfo).
func (o *OpenAI) SetEffortLevels(levels []effort.Level) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.effortLevels = levels
}

// EffortLevels are the reasoning-effort levels the server says the model's
// chat template renders, weakest first; nil when it hasn't said.
func (o *OpenAI) EffortLevels() []effort.Level { return o.levels() }

func (o *OpenAI) levels() []effort.Level {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.effortLevels
}

// learnLevels asks a router about the model just before the first request
// for it, if ServerInfo couldn't: that request is about to load the model
// anyway, so asking can't push out one the user didn't mean to replace. Not
// knowing is no failure: the request then goes out as it would have.
func (o *OpenAI) learnLevels(ctx context.Context) {
	o.mu.Lock()
	ask := o.router && !o.askedLevels && o.model != ""
	o.askedLevels = o.askedLevels || ask
	model := o.model
	o.mu.Unlock()
	if !ask {
		return
	}
	info, _, err := o.props(ctx, "/props?model="+url.QueryEscape(model))
	switch {
	case err == nil:
		o.SetEffortLevels(info.EffortLevels)
		o.learned(info)
	case ctx.Err() != nil:
		o.mu.Lock()
		o.askedLevels = false // interrupted: the next request asks again
		o.mu.Unlock()
	}
}

type chatRequest struct {
	Model              string                     `json:"model"`
	Messages           []chatMessage              `json:"messages"`
	Tools              []chatTool                 `json:"tools,omitempty"`
	Stream             bool                       `json:"stream"`
	StreamOptions      *streamOptions             `json:"stream_options,omitempty"`
	MaxTokens          int                        `json:"max_tokens,omitempty"`
	Temperature        *float64                   `json:"temperature,omitempty"`
	ReasoningEffort    string                     `json:"reasoning_effort,omitempty"`
	ChatTemplateKwargs map[string]json.RawMessage `json:"chat_template_kwargs,omitempty"`
	// The reasoning budget, for llama-server: the tokens the model may
	// think per reply, after which the server ends its thinking with the
	// message (tools/server/server-common.cpp, oaicompat_chat_params_parse).
	// Builds before b9982 read only thinking_budget_tokens, so both carry
	// it.
	ReasoningBudgetTokens  int    `json:"reasoning_budget_tokens,omitempty"`
	ThinkingBudgetTokens   int    `json:"thinking_budget_tokens,omitempty"`
	ReasoningBudgetMessage string `json:"reasoning_budget_message,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role             string         `json:"role"`
	Content          string         `json:"content"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	// Parts, when set, are the content instead of Content: text and
	// images.
	Parts []chatPart `json:"-"`
}

// chatPart is a piece of a message's content.
type chatPart struct {
	Type     string `json:"type"` // "text" or "image_url"
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url,omitempty"`
}

// MarshalJSON writes Parts as the content when there are any.
func (m chatMessage) MarshalJSON() ([]byte, error) {
	type plain chatMessage
	if m.Parts == nil {
		return json.Marshal(plain(m))
	}
	return json.Marshal(struct {
		plain
		Content []chatPart `json:"content"`
	}{plain(m), m.Parts})
}

func imagePart(img Image) chatPart {
	p := chatPart{Type: "image_url"}
	p.ImageURL = &struct {
		URL string `json:"url"`
	}{dataURL(img)}
	return p
}

// dataURL is an image as a data: URL, which both of OpenAI's APIs take.
func dataURL(img Image) string {
	return "data:" + img.MediaType + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
}

// imageNote introduces a tool's images, which follow its result in a user
// message, and imageLeftOut tells the model an older image was dropped
// (KeptImages).
func imageNote(callID string) string { return "The image from the tool call " + callID + ":" }

const imageLeftOut = "\n[Its image was left out of the conversation to save context; take a new one to see the page again.]"

type chatTool struct {
	Type     string       `json:"type"` // "function"
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type chatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"` // "function"
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// chatToolCallDelta is a piece of a streamed tool call. Servers that send a
// call whole use the same shape.
type chatToolCallDelta struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"` // a JSON string, or an object from some servers
	} `json:"function"`
}

// chatChunk is a streamed chunk, or a whole response when the server didn't
// stream.
type chatChunk struct {
	Choices []struct {
		Index        int       `json:"index"`
		Delta        chatDelta `json:"delta"`
		Message      chatDelta `json:"message"` // in a whole response
		FinishReason string    `json:"finish_reason"`
	} `json:"choices"`
	Usage   *chatUsage      `json:"usage"`
	Timings *llamaTimings   `json:"timings"`
	Error   json.RawMessage `json:"error"`
}

type chatDelta struct {
	Content          string              `json:"content"`
	Refusal          string              `json:"refusal"`
	ReasoningContent string              `json:"reasoning_content"` // llama-server, vLLM, DeepSeek
	Reasoning        string              `json:"reasoning"`         // OpenRouter, newer vLLM
	ToolCalls        []chatToolCallDelta `json:"tool_calls"`
}

type chatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	// PromptTokensDetails says how much of the prompt a cache served
	// (OpenAI, and servers that follow it).
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// llamaTimings are llama-server's statistics for a response. They arrive
// even when usage isn't requested.
type llamaTimings struct {
	CacheN     int `json:"cache_n"`
	PromptN    int `json:"prompt_n"`
	PredictedN int `json:"predicted_n"`
}

// chatMessages converts the conversation to Chat Completions messages.
// Which replies go back with their reasoning is reasoning's to say: none,
// those of the steps after the last message the user typed (the current
// turn's tool calls, which older chat templates such as Qwen3's render
// with their reasoning), or all of them.
func chatMessages(system string, msgs []Message, reasoning reasoningMode) []chatMessage {
	out := make([]chatMessage, 0, len(msgs)+1)
	if system != "" {
		out = append(out, chatMessage{Role: "system", Content: system})
	}
	lastUser := -1
	for i, m := range msgs {
		if m.Role == RoleUser && m.Text() != "" && !m.hasToolResults() {
			lastUser = i
		}
	}
	kept := keptImages(msgs)
	for i, m := range msgs {
		if m.Role == RoleAssistant {
			cm := chatMessage{Role: "assistant", Content: m.Text()}
			for _, p := range m.Parts {
				switch {
				case p.Kind == PartToolCall && p.ToolCall != nil:
					tc := chatToolCall{ID: p.ToolCall.ID, Type: "function"}
					tc.Function.Name = p.ToolCall.Name
					tc.Function.Arguments = string(p.ToolCall.Args)
					if tc.Function.Arguments == "" {
						tc.Function.Arguments = "{}"
					}
					cm.ToolCalls = append(cm.ToolCalls, tc)
				case p.Kind == PartReasoning && (reasoning == reasoningAll || reasoning == reasoningTurn && i > lastUser):
					cm.ReasoningContent += p.Text
				}
			}
			out = append(out, cm)
			continue
		}
		// A user message: tool results become tool messages, their images
		// and any text a user message after them.
		var images []chatPart
		for _, p := range m.Parts {
			if p.Kind == PartToolResult && p.ToolResult != nil {
				r := p.ToolResult
				content := r.Content
				if r.IsError {
					content = "Error: " + content
				}
				switch {
				case len(r.Images) > 0 && kept[r]:
					images = append(images, chatPart{Type: "text", Text: imageNote(r.CallID)})
					for _, img := range r.Images {
						images = append(images, imagePart(img))
					}
				case len(r.Images) > 0:
					content += imageLeftOut
				}
				out = append(out, chatMessage{Role: "tool", ToolCallID: r.CallID, Content: content})
			}
		}
		if images != nil {
			out = append(out, chatMessage{Role: "user", Parts: images})
		}
		text := m.Text()
		if text == "" {
			continue
		}
		if last := len(out) - 1; last >= 0 && out[last].Role == "user" {
			// A reply cancelled before it produced anything leaves two user
			// messages in a row, which some chat templates reject.
			if out[last].Parts != nil {
				out[last].Parts = append(out[last].Parts, chatPart{Type: "text", Text: text})
			} else {
				out[last].Content += "\n\n" + text
			}
			continue
		}
		out = append(out, chatMessage{Role: "user", Content: text})
	}
	return out
}

func chatTools(specs []ToolSpec) []chatTool {
	var out []chatTool
	for _, s := range specs {
		out = append(out, chatTool{Type: "function", Function: chatFunction{Name: s.Name, Description: s.Description, Parameters: s.Schema}})
	}
	return out
}

func (o *OpenAI) requestBody(req Request) ([]byte, error) {
	body := chatRequest{
		Model:              o.model,
		Messages:           chatMessages(req.System, req.Messages, o.reasoningMode()),
		Tools:              chatTools(req.Tools),
		Stream:             true,
		MaxTokens:          req.MaxTokens,
		Temperature:        req.Temperature,
		ReasoningEffort:    string(effort.Fit(req.Effort, o.levels())),
		ChatTemplateKwargs: o.opts.ChatTemplateKwargs,
	}
	if o.opts.StreamUsage {
		body.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	if req.ReasoningBudget > 0 {
		body.ReasoningBudgetTokens, body.ThinkingBudgetTokens = req.ReasoningBudget, req.ReasoningBudget
		if _, own := o.opts.ExtraBody["reasoning_budget_message"]; !own {
			body.ReasoningBudgetMessage = prompt.ReasoningBudgetMessage
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return withExtraBody(data, o.opts.ExtraBody)
}

// withExtraBody adds the provider's extra_body fields to a marshalled
// request. They never replace a field the adapter set.
func withExtraBody(data []byte, extra map[string]json.RawMessage) ([]byte, error) {
	if len(extra) == 0 {
		return data, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	for k, v := range extra {
		if _, set := fields[k]; !set {
			fields[k] = v
		}
	}
	return json.Marshal(fields)
}

// Stream sends req and returns the streamed response.
func (o *OpenAI) Stream(ctx context.Context, req Request) (Stream, error) {
	if o.responses {
		return o.streamResponses(ctx, req)
	}
	o.learnLevels(ctx)
	body, err := o.requestBody(req)
	if err != nil {
		return nil, err
	}
	s, whole, err := o.post(ctx, "/chat/completions", body)
	if err != nil {
		return nil, err
	}
	if whole {
		s.readWhole()
	}
	return s, nil
}

// post sends a request to path under the base URL and returns the stream
// of its response, ready to read; whole says the server answered with
// plain JSON instead of events (it ignored "stream": true), for the
// caller to read at once.
func (o *OpenAI) post(ctx context.Context, path string, body []byte) (s *openAIStream, whole bool, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+path, bytes.NewReader(body))
	if err != nil {
		cancel(nil)
		return nil, false, err
	}
	o.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	resp, err := o.client.Do(httpReq)
	if err != nil {
		err = o.transportError(ctx, err)
		cancel(nil)
		return nil, false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		err := o.apiError(resp)
		resp.Body.Close()
		cancel(nil)
		return nil, false, err
	}

	s = &openAIStream{ctx: ctx, cancel: cancel, body: resp.Body, provider: o.name, redactor: o.redactor}
	if isJSON(resp.Header.Get("Content-Type")) {
		return s, true, nil
	}
	s.idle = newIdleReader(resp.Body, o.streamIdle, func() {
		cancel(&IdleError{Provider: o.name, After: o.streamIdle})
	})
	s.sse = newSSEReader(s.idle)
	return s, false, nil
}

// Models lists the models the server offers.
func (o *OpenAI) Models(ctx context.Context) ([]ModelInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	o.setHeaders(req)
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, o.transportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, o.apiError(resp)
	}
	var body struct {
		Data []struct {
			ID          string `json:"id"`
			MaxModelLen int    `json:"max_model_len"` // vLLM
			Meta        struct {
				NCtx      int `json:"n_ctx"`       // llama-server
				NCtxTrain int `json:"n_ctx_train"` // what the model was trained for
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxEventSize)).Decode(&body); err != nil {
		return nil, fmt.Errorf("%s sent a malformed model list: %v", o.name, err)
	}
	models := make([]ModelInfo, 0, len(body.Data))
	for _, m := range body.Data {
		models = append(models, ModelInfo{ID: m.ID, ContextWindow: max(m.MaxModelLen, m.Meta.NCtx), Trained: m.Meta.NCtxTrain})
	}
	return models, nil
}

// ServerInfo is what llama-server reports about itself.
type ServerInfo struct {
	// ContextWindow is the context of one request slot; 0 when unknown.
	ContextWindow int
	// EffortLevels are the reasoning-effort levels the chat template renders
	// distinctly, weakest first; nil when it has none.
	EffortLevels []effort.Level
	// PreservesReasoning says the chat template keeps the reasoning of
	// earlier replies when it is sent back: llama-server renders a test
	// conversation to find out (supports_preserve_reasoning, common/jinja/
	// caps.cpp).
	PreservesReasoning bool
	// Slots is how many requests the server serves at once (total_slots,
	// its --parallel); 0 when unknown.
	Slots int
}

// ServerInfo reads llama-server's GET /props, at the root of the server
// rather than under /v1. Other servers answer it with an error.
//
// In router mode the root says nothing about any model. Asking about one
// loads it unless told not to, and loading one can push out another, perhaps
// one the user is working with, so this asks only about a model that is
// loaded already; else the first request for it does (learnLevels).
func (o *OpenAI) ServerInfo(ctx context.Context) (ServerInfo, error) {
	info, role, err := o.props(ctx, "/props")
	if err != nil || role != "router" {
		if err == nil {
			o.learned(info)
		}
		return info, err
	}
	o.mu.Lock()
	o.router, o.askedLevels = true, false
	model := o.model
	o.mu.Unlock()
	if model == "" || !o.modelLoaded(ctx, model) {
		return info, nil
	}
	own, _, err := o.props(ctx, "/props?model="+url.QueryEscape(model)+"&autoload=false")
	if err != nil {
		return info, nil
	}
	o.mu.Lock()
	o.askedLevels = true
	o.mu.Unlock()
	o.learned(own)
	return own, nil
}

// modelLoaded reports whether a router has a model loaded at the moment.
func (o *OpenAI) modelLoaded(ctx context.Context, model string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.baseURL+"/models", nil)
	if err != nil {
		return false
	}
	o.setHeaders(req)
	resp, err := o.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var body struct {
		Data []struct {
			ID     string `json:"id"`
			Status struct {
				Value string `json:"value"`
			} `json:"status"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, maxEventSize)).Decode(&body) != nil {
		return false
	}
	for _, m := range body.Data {
		if m.ID == model {
			return m.Status.Value == "loaded"
		}
	}
	return false
}

// props reads a /props address, and the role the server says it has.
func (o *OpenAI) props(ctx context.Context, path string) (ServerInfo, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serverRoot(o.baseURL)+path, nil)
	if err != nil {
		return ServerInfo{}, "", err
	}
	o.setHeaders(req)
	resp, err := o.client.Do(req)
	if err != nil {
		return ServerInfo{}, "", o.transportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ServerInfo{}, "", o.apiError(resp)
	}
	var body struct {
		Role                      string `json:"role"`
		TotalSlots                int    `json:"total_slots"`
		DefaultGenerationSettings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		ChatTemplateCaps struct {
			ReasoningEffortLevels     []effort.Level `json:"reasoning_effort_levels"`
			SupportsPreserveReasoning bool           `json:"supports_preserve_reasoning"`
		} `json:"chat_template_caps"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxEventSize)).Decode(&body); err != nil {
		return ServerInfo{}, "", fmt.Errorf("%s sent malformed /props: %v", o.name, err)
	}
	return ServerInfo{
		ContextWindow:      body.DefaultGenerationSettings.NCtx,
		EffortLevels:       body.ChatTemplateCaps.ReasoningEffortLevels,
		PreservesReasoning: body.ChatTemplateCaps.SupportsPreserveReasoning,
		Slots:              body.TotalSlots,
	}, body.Role, nil
}

// Health asks llama-server or vLLM whether the server is ready to serve:
// GET /health at the server root. Other servers usually answer 404.
func (o *OpenAI) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serverRoot(o.baseURL)+"/health", nil)
	if err != nil {
		return err
	}
	o.setHeaders(req)
	resp, err := o.client.Do(req)
	if err != nil {
		return o.transportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return o.apiError(resp)
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return nil
}

// serverRoot strips the API version from a base URL such as
// http://host:8084/v1.
func serverRoot(baseURL string) string {
	return strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
}

func (o *OpenAI) setHeaders(req *http.Request) {
	req.Header.Set("User-Agent", app.Name+"/"+app.Version)
	if o.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+o.apiKey)
	}
}

// transportError describes a failed request. A cancelled context is
// returned as its cause.
func (o *OpenAI) transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return o.redactor.Error(fmt.Errorf("%s: %w", o.name, err))
}

func (o *OpenAI) apiError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	return &APIError{
		Provider:   o.name,
		Status:     resp.StatusCode,
		Message:    o.redactor.String(errorMessage(data)),
		RetryAfter: retryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}
}

// errorMessage extracts the message from an error body in the shapes that
// OpenAI-compatible servers use, falling back to the raw text.
func errorMessage(data []byte) string {
	var body struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"` // vLLM
	}
	if json.Unmarshal(data, &body) == nil {
		if msg := errorText(body.Error); msg != "" {
			return msg
		}
		if body.Message != "" {
			return body.Message
		}
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "(no message)"
	}
	if len(text) > 500 {
		text = strings.ToValidUTF8(text[:500], "") + "…"
	}
	return text
}

// errorText reads an "error" value: an object with a message, or a string.
func errorText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Message != "" {
		return obj.Message
	}
	return string(raw)
}

func retryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if secs, err := strconv.Atoi(value); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

func isJSON(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "application/json"
}

type openAIStream struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	body     io.ReadCloser
	sse      *sseReader
	idle     *idleReader
	provider string
	redactor *config.Redactor

	queue   []Event
	finish  string // finish_reason, once the server has sent one
	usage   *Usage
	calls   []*streamCall       // tool calls in the order they began
	byIndex map[int]*streamCall // the same, by the server's index
	ended   bool                // Done is queued
	err     error               // returned once the queue is empty
	closed  bool

	// For the Responses API (responses.go): its events are handled by
	// handleResponses, its calls are keyed by their output item's ID, and
	// a reasoning item's summary comes in parts.
	responses    bool
	byItem       map[string]*streamCall
	summaryParts int
}

// streamCall is a tool call being assembled from a stream.
type streamCall struct {
	id, name string
	started  bool            // ToolCallStart has been queued
	pending  strings.Builder // arguments that arrived before the name
	args     int             // bytes of arguments queued (Responses API)
	ended    bool            // ToolCallEnd has been queued (Responses API)
}

func (s *openAIStream) Recv() (Event, error) {
	for len(s.queue) == 0 {
		if s.err != nil {
			return nil, s.err
		}
		if s.ended {
			s.err = io.EOF
			s.Close()
			continue
		}
		ev, err := s.sse.Next()
		if err == nil {
			err = s.handle(ev)
		}
		if err != nil {
			s.fail(err)
		}
	}
	ev := s.queue[0]
	s.queue = s.queue[1:]
	return ev, nil
}

func (s *openAIStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.idle != nil {
		s.idle.stop()
	}
	s.cancel(nil)
	return s.body.Close()
}

func (s *openAIStream) handle(ev sseEvent) error {
	if s.responses {
		return s.handleResponses(ev)
	}
	if ev.Data == "[DONE]" {
		s.end()
		return nil
	}
	var chunk chatChunk
	if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
		if ev.Type == "error" {
			return &APIError{Provider: s.provider, Message: s.redactor.String(ev.Data)}
		}
		return fmt.Errorf("malformed chunk: %v", err)
	}
	if msg := errorText(chunk.Error); msg != "" || ev.Type == "error" {
		if msg == "" {
			msg = ev.Data
		}
		return &APIError{Provider: s.provider, Message: s.redactor.String(msg)}
	}
	for _, c := range chunk.Choices {
		if c.Index != 0 {
			continue // only one choice is ever requested
		}
		s.addDelta(c.Delta)
		if c.FinishReason != "" {
			s.finish = c.FinishReason
		}
	}
	s.addUsage(chunk)
	return nil
}

// readWhole turns a non-streamed response into events.
func (s *openAIStream) readWhole() {
	data, err := io.ReadAll(io.LimitReader(s.body, maxEventSize))
	if err != nil {
		s.fail(err)
		return
	}
	var chunk chatChunk
	if err := json.Unmarshal(data, &chunk); err != nil {
		s.fail(fmt.Errorf("malformed response: %v", err))
		return
	}
	if msg := errorText(chunk.Error); msg != "" {
		s.fail(&APIError{Provider: s.provider, Message: s.redactor.String(msg)})
		return
	}
	for _, c := range chunk.Choices {
		if c.Index == 0 {
			s.addDelta(c.Message)
			s.finish = c.FinishReason
		}
	}
	s.addUsage(chunk)
	s.end()
}

func (s *openAIStream) addDelta(d chatDelta) {
	reasoning := d.ReasoningContent
	if reasoning == "" {
		reasoning = d.Reasoning // some servers send both, with the same text
	}
	if reasoning != "" {
		s.queue = append(s.queue, ReasoningDelta{Text: reasoning})
	}
	if d.Content != "" {
		s.queue = append(s.queue, TextDelta{Text: d.Content})
	}
	if d.Refusal != "" {
		s.queue = append(s.queue, TextDelta{Text: d.Refusal})
	}
	for _, tc := range d.ToolCalls {
		s.addToolCall(tc)
	}
}

// addToolCall takes one piece of a tool call. Pieces carry the server's
// index; the id and name usually come with the first piece and the
// arguments in string fragments to concatenate.
func (s *openAIStream) addToolCall(d chatToolCallDelta) {
	c := s.findCall(d)
	if c.id == "" {
		c.id = d.ID
	}
	if c.name == "" {
		c.name = d.Function.Name
	}
	args := argumentText(d.Function.Arguments)
	if !c.started {
		c.pending.WriteString(args)
		if c.name == "" {
			return
		}
		if c.id == "" {
			c.id = fmt.Sprintf("call_%d", len(s.calls)-1)
		}
		c.started = true
		s.queue = append(s.queue, ToolCallStart{ID: c.id, Name: c.name})
		args = c.pending.String()
	}
	if args != "" {
		s.queue = append(s.queue, ToolCallArgsDelta{ID: c.id, Args: args})
	}
}

func (s *openAIStream) findCall(d chatToolCallDelta) *streamCall {
	if d.Index != nil {
		if c, ok := s.byIndex[*d.Index]; ok {
			return c
		}
		c := &streamCall{}
		if s.byIndex == nil {
			s.byIndex = map[int]*streamCall{}
		}
		s.byIndex[*d.Index] = c
		s.calls = append(s.calls, c)
		return c
	}
	// Without an index, a new id starts a new call.
	if n := len(s.calls); n > 0 && (d.ID == "" || s.calls[n-1].id == d.ID) {
		return s.calls[n-1]
	}
	c := &streamCall{}
	s.calls = append(s.calls, c)
	return c
}

// argumentText returns a piece of tool-call arguments: the text of a JSON
// string, or the raw JSON of an object, which some servers send instead.
func argumentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// addUsage records usage, preferring the usage chunk over llama-server's
// timings.
func (s *openAIStream) addUsage(chunk chatChunk) {
	switch {
	case chunk.Usage != nil:
		s.usage = &Usage{Input: chunk.Usage.PromptTokens, Output: chunk.Usage.CompletionTokens}
		if d := chunk.Usage.PromptTokensDetails; d != nil {
			s.usage.CacheRead = d.CachedTokens
		}
	case chunk.Timings != nil && s.usage == nil:
		t := chunk.Timings
		s.usage = &Usage{Input: t.CacheN + t.PromptN, Output: t.PredictedN, CacheRead: t.CacheN}
	}
}

func (s *openAIStream) end() {
	for _, c := range s.calls {
		if c.started && !c.ended {
			c.ended = true
			s.queue = append(s.queue, ToolCallEnd{ID: c.id})
		}
	}
	if s.usage != nil {
		s.queue = append(s.queue, *s.usage)
	}
	s.queue = append(s.queue, Done{StopReason: stopReason(s.finish)})
	s.ended = true
}

// fail ends the stream with err, unless the server merely left out [DONE].
func (s *openAIStream) fail(err error) {
	var apiErr *APIError
	switch {
	case s.ctx.Err() != nil:
		err = context.Cause(s.ctx) // cancelled by the caller, or the idle timer fired
	case err == io.EOF && s.finish != "":
		s.end()
		return
	case err == io.EOF:
		err = fmt.Errorf("%s: %w", s.provider, ErrIncomplete)
	case !errors.As(err, &apiErr):
		err = s.redactor.Error(fmt.Errorf("reading the response from %s: %w", s.provider, err))
	}
	s.err = err
	s.Close()
}

func stopReason(finish string) StopReason {
	switch finish {
	case "stop", "":
		return StopEnd
	case "length":
		return StopMaxTokens
	case "tool_calls", "function_call":
		return StopToolUse
	case "content_filter":
		return StopFiltered
	}
	return StopReason(finish)
}
