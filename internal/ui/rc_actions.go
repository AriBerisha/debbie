package ui

import (
	"context"
	"errors"
	"strings"
	"unicode"

	"debbie/internal/agent"
	"debbie/internal/config"
	"debbie/internal/remote"
	"debbie/internal/tools"
)

// Only the operations below are exposed remotely. In particular, a command
// may not launch a wizard, grant persistent permissions, change providers,
// edit config or change the authenticator. Browser-only commands never
// reach the dispatcher.
var rcCommands = []remote.Command{
	{Name: "/help", About: "Show remote commands"},
	{Name: "/help tools", About: "List available tools"},
	{Name: "/files", About: "Browse the workspace"},
	{Name: "/context", About: "Adjust context size and auto-compact"},
	{Name: "/cost", About: "See session costs"},
	{Name: "/effort", About: "Set reasoning effort for this session"},
	{Name: "/mode", About: "Check approvals or enter plan mode"},
	{Name: "/model", About: "See the model or switch in a Cozy session"},
	{Name: "/new", About: "Start a Cozy session in a project folder"},
	{Name: "/sessions", About: "See Cozy sessions and subagents"},
	{Name: "/compact", About: "Summarize this conversation"},
	{Name: "/compact auto", About: "Choose when to summarize automatically"},
	{Name: "/btw", About: "Ask a side question"},
	{Name: "/goal", About: "Set, inspect or clear a goal"},
	{Name: "/skill", About: "List skills or show details"},
	{Name: "/web", About: "Check web access or turn it off"},
	{Name: "/theme", About: "Choose Cozy, Dark or Plain"},
	{Name: "/clear", About: "Start a new conversation"},
	{Name: "/lock", About: "Sign out of this browser"},
}

var (
	errBusy  = errors.New("A turn is in progress. Wait for it to finish or stop it first.")
	errStale = errors.New("That request is no longer active.")
	errLocal = errors.New("That command is available only at the terminal. Use /help for remote commands.")
	errInput = errors.New("Invalid input.")
)

// A request is consumed on the terminal's event loop. Don't send it through
// the editor: a user's local draft and paste chips must stay private.
func (f *fullscreen) handleRemote(req remote.Request) {
	if !req.Live() || f.rc == nil {
		req.Finish(errStale)
		return
	}
	err := f.rc.group.action(req.Action)
	f.publishRemote()
	req.Finish(err)
}

func safeInput(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return (unicode.IsControl(r) && r != '\n' && r != '\t') || inChipArea(r)
	}) < 0
}

func (f *fullscreen) remoteAction(a remote.Action) error {
	r := f.rc
	if r == nil || !safeInput(a.Text) {
		return errInput
	}
	if f.changingProvider && a.Kind != "cancel" {
		return errBusy
	}
	switch a.Kind {
	case "tune":
		if a.ID == 0 || a.ID != f.remoteTuning().ID {
			return errStale
		}
		return f.applyRemoteTuning(a)
	case "cancel":
		if !f.busy || f.cancel == nil || a.ID == 0 || r.turn != a.ID || r.started != f.turnStart {
			return errStale
		}
		f.interrupt("remote")
		return nil
	case "approve", "deny", "answer", "skip":
		return f.remoteAnswer(a)
	case "send":
		text := strings.TrimSpace(a.Text)
		if text == "" || len(text) > 64000 || len(a.Paths) > 8 {
			return errInput
		}
		if f.panel != nil {
			if p, ok := f.panel.(*rcPanel); !ok || p.stage != "link" {
				return errors.New("Finish the open terminal prompt first.")
			}
		}
		if strings.HasPrefix(text, "/") {
			if len(a.Paths) != 0 {
				return errors.New("Send attachments with a message.")
			}
			return f.remoteSlash(text)
		}
		if f.busy {
			return errBusy
		}
		if len(a.Paths) > 0 && r.files == nil {
			return tools.ErrUnavailable
		}
		for _, name := range a.Paths {
			if !safeInput(name) || len(name) > 4096 || name == "" {
				return errInput
			}
		}
		if f.goal != nil {
			f.goal.paused, f.goal.quiet = false, 0
		}
		f.scroll = 0
		f.startTurn(text, func(ctx context.Context) (string, []attached, error) {
			return remoteAttachments(ctx, r.files, text, a.Paths)
		})
		return nil
	}
	return errInput
}

func (f *fullscreen) remoteAnswer(a remote.Action) error {
	r := f.rc
	if r.pending == nil || a.ID != r.pending.ID || r.asking != f.panel {
		return errStale
	}
	if r.pending.LocalOnly && a.Kind != "deny" {
		return errors.New("This request is too large to approve remotely.")
	}
	switch p := f.panel.(type) {
	case *approvalPanel:
		if p.noting || p.reply == nil || (a.Kind != "approve" && a.Kind != "deny") {
			return errStale
		}
		if len(a.Text) > 4096 || a.Kind == "approve" && a.Text != "" {
			return errInput
		}
		p.answer(agent.Approval{Allow: a.Kind == "approve", Note: strings.TrimSpace(a.Text)})
	case *askPanel:
		if p.reply == nil || (a.Kind != "answer" && a.Kind != "skip") {
			return errStale
		}
		if a.Kind == "skip" {
			p.answer(false)
			break
		}
		if len(a.Answers) != len(p.qs) {
			return errInput
		}
		reply := askReply{answered: true}
		for i, answer := range a.Answers {
			q := p.qs[i]
			chosen := agent.Answer{Typed: strings.TrimSpace(answer.Text)}
			if len(answer.Text) > 4096 || !safeInput(answer.Text) || !q.Multi && (len(answer.Selected) > 1 || len(answer.Selected) > 0 && chosen.Typed != "") {
				return errInput
			}
			used := make(map[int]bool)
			for _, index := range answer.Selected {
				if index < 0 || index >= len(q.Options) || used[index] {
					return errInput
				}
				used[index] = true
				chosen.Picked = append(chosen.Picked, q.Options[index].Label)
			}
			if len(chosen.Picked) == 0 && chosen.Typed == "" {
				return errors.New("Answer each question or skip the request.")
			}
			reply.answers = append(reply.answers, chosen)
		}
		p.reply <- reply
		p.reply = nil
	default:
		return errStale
	}
	f.closePanel()
	f.flash("answered from the remote browser")
	return nil
}

// A typed mention and a selection in the file pane use the same policy.
// Explicit selections support spaces. Resource mentions don't reach MCP.
func remoteAttachments(ctx context.Context, files *tools.SharedFiles, text string, paths []string) (string, []attached, error) {
	if files == nil {
		return text, nil, nil
	}
	remaining := 256 << 10
	budget := 8
	seen := map[string]bool{}
	var blocks []string
	var notes []attached
	add := func(name string, explicit bool) error {
		if seen[name] {
			return nil
		}
		seen[name] = true
		if err := ctx.Err(); err != nil {
			return err
		}
		if budget == 0 {
			return errors.New("Attach up to eight files at once.")
		}
		budget--
		a, err := files.Attach(name)
		if err != nil {
			if explicit {
				return err
			}
			if strings.ContainsAny(name, "/.") {
				notes = append(notes, attached{text: "not attached: " + name})
			}
			return nil
		}
		if len(a.Text) > remaining {
			return errors.New("Remote attachments exceed 256 KiB. Choose fewer or smaller files.")
		}
		remaining -= len(a.Text)
		block, note := fileAttachment(a)
		blocks = append(blocks, block)
		notes = append(notes, note)
		return nil
	}
	for _, name := range paths {
		if err := add(name, true); err != nil {
			return "", nil, err
		}
	}
	for _, word := range strings.Fields(text) {
		if strings.HasPrefix(word, "@") && len(word) > 1 {
			if err := add(strings.TrimRight(word[1:], ".,;!?)]}\"'"), false); err != nil {
				return "", nil, err
			}
		}
	}
	if len(blocks) > 0 {
		text += "\n\n" + strings.Join(blocks, "\n\n")
	}
	return text, notes, nil
}

// A browser can undo its own switch from default to plan. A later choice
// made at the terminal takes precedence, even if it reselects plan.
func (f *fullscreen) clearRemotePlan() {
	if f.rc != nil {
		f.rc.planFromRemote = false
	}
}

func (f *fullscreen) remoteSlash(text string) error {
	name, arg, _ := strings.Cut(text, " ")
	arg = strings.TrimSpace(arg)
	if f.busy && name != "/btw" && name != "/cost" && name != "/help" && name != "/context" && name != "/model" && !(name == "/goal" && (arg == "" || goalOff[arg])) {
		return errBusy
	}
	r, s := f.rc, f.opts.Session
	switch name {
	case "/help":
		if arg == "tools" {
			f.toolsList()
			return nil
		}
		if arg != "" {
			return errInput
		}
		var lines []string
		for _, c := range rcCommands {
			lines = append(lines, c.Name+"   "+c.About)
		}
		f.say(strings.Join(lines, "\n"), ink{})
	case "/cost":
		if len(strings.Fields(arg)) > 1 {
			return errLocal
		}
		f.costCommand(arg)
	case "/context":
		return f.remoteContextArgs(arg)
	case "/model":
		if arg != "" {
			return f.remoteModel(arg)
		}
		f.say(f.bannerDetail(), ink{})
	case "/mode":
		switch arg {
		case "":
			f.say("Approval mode: "+s.Mode()+" ("+modeDescriptions[s.Mode()]+"). /mode plan limits the session to reads.", ink{})
		case "plan":
			canRestore := s.Mode() == config.ApprovalDefault || s.Mode() == config.ApprovalPlan && r.planFromRemote
			f.modeCommand(arg)
			r.planFromRemote = canRestore
		case "default":
			if s.Mode() != config.ApprovalDefault && !(s.Mode() == config.ApprovalPlan && r.planFromRemote) {
				return errLocal
			}
			f.modeCommand(arg)
			r.planFromRemote = false
		default:
			return errLocal
		}
	case "/effort":
		if arg == "" {
			f.say("Effort: "+effortText(s.Effort(), f.opts.EffortLevels)+". Choices: "+effortChoices(f.opts.EffortLevels), ink{})
			return nil
		}
		return f.applyRemoteTuning(remote.Action{Effort: arg})
	case "/btw":
		if arg == "" {
			return errors.New("Use /btw followed by a side question.")
		}
		if f.btwAsking() != nil {
			return errBusy
		}
		f.ask(arg)
		r.aside = f.btws[len(f.btws)-1]
		r.asideMessage = &remote.Message{ID: r.id()}
	case "/skill":
		if arg != "" && !strings.HasPrefix(arg, "info ") {
			return errLocal
		}
		f.command(text)
	case "/web":
		if arg != "" && arg != "off" {
			return errLocal
		}
		f.command(text)
	case "/goal":
		f.goalCommand(arg)
	case "/compact":
		if value, auto := subArgument(arg, "auto"); auto {
			return f.remoteCompactArgs(value)
		}
		f.compact(arg, f.sendQueued)
	case "/clear":
		if arg != "" {
			return errInput
		}
		r.aside = nil
		f.command(name)
	default:
		return errLocal
	}
	return nil
}
