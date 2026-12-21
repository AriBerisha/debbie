# debbie

A terminal coding agent for the models you run. One static binary, written in Go with the
standard library and nothing else. It talks to the model endpoint you configure and to
nothing else unless you turn more on: no telemetry, no update checks, no accounts.

- Self-hosted first: llama-server, vLLM, Ollama, LM Studio, any OpenAI-compatible URL.
- Cloud when you want it: Claude, OpenAI, Gemini, Kimi, with your own API key.
- Windows, macOS and Linux.

## Install

Windows (PowerShell):

```powershell
irm https://debbie.sh/install.ps1 | iex
```

macOS and Linux:

```sh
curl -fsSL https://debbie.sh/install.sh | sh
```

Or build it yourself with Go 1.27 or newer:

```sh
go build ./cmd/debbie
./debbie install    # puts debbie on your PATH; "debbie uninstall" undoes it
```

Then run `debbie` in a project folder. The first start asks which model provider you use,
checks the connection and saves it. Settings are kept in one JSON file under your user
profile, readable only by your account; your input history and saved conversations are kept
under your profile too.

## Using it

Type what you want done. The agent reads and searches the project, edits files and runs
commands, asking before each edit and command unless you choose another mode. A few
commands:

| Command | What it does |
|---|---|
| `/provider` | switch between your providers, or add one |
| `/model` | switch the model of the current provider |
| `/mode` | plan, default, editor, auto or yolo: how much runs without asking |
| `/effort` | how hard the model reasons; `/effort budget` caps its thinking per reply, for llama-server |
| `/compact` | summarize the conversation to free context; `/compact auto` sets when it happens by itself |
| `/context` | the model's context size, what the server says it takes, and when to compact, saved per model |
| `/resume` | go back to an earlier conversation in this folder (`debbie -c` resumes the latest); `/resume rename` names this one |
| `/rc` | remote control from a browser of yours, off until you start it here; `/rc off` or Ctrl+G stops it |
| `/cost` | what the session cost, per model; set your own prices per million tokens |
| `/web` | web access for the agent: off (the default), safe or yolo; `/web browser` for Chrome's connection |
| `/help` | the rest; `/help tools` lists the tools |

In the input box, Ctrl+Z and Ctrl+Y undo and redo, Ctrl+R searches the messages you sent
before, Ctrl+F finds text in the conversation, and Ctrl+↑ ↓ jump between your messages.
`/provider edit <name>` changes one setting of a provider at a time; the rest stay as they
are.

## Remote control and Cozy sessions

Remote control is off until you turn it on in the terminal, each time. `debbie` listens on
no port by itself, and no setting, flag or message from the model can start it. `/rc` (or
`/rc dark`, `/rc plain` for another look) shows what a paired browser will be able to do
and where it will listen, and waits for your choice; Enter keeps it off. Once you start
it, `debbie` shows a pairing link with its QR code, good once and for five minutes. Whoever
opens it first can read the conversation and the project's files, send prompts and approve
commands as you, so keep the link to yourself. `/rc off`, Ctrl+G or quitting stops it at
once, and `/rc status` shows what is open.

Where it listens is yours to tick in that panel, with the arrow keys and Space:

- **This computer** always: a browser on the same machine needs nothing else.
- **A network of this computer's**: its Wi-Fi, Ethernet or VPN address, each listed by
  name. A phone on that network opens the link as it is. This is plain HTTP, which that
  network can read, so tick networks you trust.
- **All interfaces**: every address the computer has, a public one included if it has one.

`debbie` remembers what you ticked and keeps the same port, so the next `/rc` is one
choice. It starts no tunnel and no proxy: to reach it from anywhere else, point your own
(a VPN, Cloudflare Tunnel, ngrok, a reverse proxy) at the port it shows, and tell it the
address once with `/rc url https://your-address`. From then on the links are made for
that address; `/rc url off` forgets it. Whatever serves that address can read what passes
through it, so use one you trust.

A link alone pairs. For a code on top of it, set up an authenticator app with
`/rc otp setup` (time-based codes of six digits): pairing then takes the link and a fresh
code, and `/rc otp` replaces or removes it. The browser locks after fifteen minutes
without your input; a fresh code unlocks it, or a new link from the terminal where there
is no authenticator. One browser is paired at a time.

The first chat in the browser is your terminal's. **New session** starts another
independent conversation, a Cozy session, in a folder of the project and on a model of its
own, up to five beside the terminal's; agents show under the session they belong to. Tap
the context readout below the message box, or type `/context`, for the **Context & effort**
sliders: they change the selected session and never your saved settings. Providers, the
authenticator, pairing links and the wider approval modes stay in the terminal, and the
browser approves one tool call at a time. Files in the browser are read-only and leave out
dotfiles, ignored paths and key files, but a command you approve there runs as you, as in
the terminal.

## Agents

On any provider, the model can start agents when a job splits into independent parts: several
side by side, or in the background while it keeps working, in which case the agent's report
reaches it by itself. In the fullscreen UI, ↓ from an empty input box shows them: Enter opens
one, Delete or Ctrl+C in its view stops it. `/effort ultraworkflow` pushes the model to split
substantial work; it reasons at high effort then.

Agents can run on something cheaper than the conversation. `/provider workers` picks what they
run on, a step at a time: the provider, then one of the models its server lists (type to narrow
the list), then that model's context size and the agents' effort, on two sliders. Esc goes back
a step; Enter on the sliders saves all of it. `/provider` leads there too. Or name them in one
line:

```text
/provider workers home                     a Claude lead with workers on your local server
/provider workers claude claude-haiku-5-5  the same provider, another model
/provider workers home qwen3.8-flash low   with a model and an effort of their own
/provider workers off                      back to the conversation's
```

Each model has its own context size, the one `/context` sets: agents on another model than
their provider's own go by that model's size, or by what the server says when none is set.

Unless you set an effort for them, agents reason at the conversation's, at most medium. Up to
four run at once on a cloud provider; on a server of your own, `subagents.max_parallel` decides
(1 by default, since each llama-server slot gets its share of the context). What they spend
shows in `/cost`, per model.

The model knows what its agents run on, how many run at a time, and whether they see images, so
it can keep work that takes looking at a picture for itself. `read_file` shows a model PNG, JPEG,
GIF and WebP images if its provider has `vision` on, as Claude does; `@shot.png` asks it to.

## The desktop

A model that sees images can also see and use your desktop, on Windows, macOS and Linux, without
writing scripts of its own for it:

| Tool | What it does |
|---|---|
| `desktop_windows` | lists the open windows: app, title, place, which has the focus |
| `desktop_screenshot` | the whole screen, or one window (even behind others), or a zoom into part of the last screenshot |
| `desktop_focus` | brings a window to the front, as when you ask it to open a program that is already running |
| `desktop_mouse` | moves, clicks (left, right, middle, double), drags and scrolls, at pixels of the last screenshot; a window's screenshot brings that window forward first |
| `desktop_keys` | types text and presses keys such as `ctrl+s` or `enter` |

Screenshots are scaled to about 1,500 pixels across, which is what a model reads anyway, and an
action can return the next screenshot itself, saving a round trip. The first screenshot of a
session asks you (yolo doesn't); the mouse and keys ask as commands do, where "yes for this
session" covers them all (bringing a window to the front counts as using them), and plan and
editor mode leave them out.

- **macOS** asks you to allow your terminal app for Screen Recording, Accessibility and, to type
  text, Automation of System Events.
- **Linux** works on X11 directly. On Wayland, screenshots of the whole desktop need `grim`,
  `gnome-screenshot` or `spectacle`, and windows, the mouse and the keys go through XWayland, so
  they reach X11 apps; where the compositor doesn't let programs move the pointer, debbie says so
  instead of clicking somewhere else.

## Web access and the Chrome extension

Web access is off until you turn it on. With it on, the agent uses your own Chrome through a
companion extension: it opens pages, reads them, clicks and scrolls, and a model that sees
images can take screenshots. It works only on the sites you allow (when the agent needs
another, a window in Chrome asks you whether to allow it) and in a tab of its own, types
nothing, and asks before a click that buys, posts, signs in or deletes. The extension ships
inside the binary, makes no network requests of its own and never updates itself. `debbie
browser install` sets it up; in a session, `/web browser install` walks you through loading it
in Chrome. On macOS the extension's folder is under `~/Library/Application Support/debbie`,
which Finder hides: in Chrome's folder picker, press Command-Shift-G and paste the path, or
drag the folder, which the setup can show in Finder, onto the extensions page.

## Privacy

`debbie` opens connections only to the model endpoint you configured and to the MCP servers
you list; web pages are opened by your own Chrome. Keys stay in your config file, readable
only by your account, and are stripped from the environment of every command it runs. What a
web page or an MCP server says is handled as untrusted data.

It listens on no port unless you turn remote control on with `/rc` and confirm it in the
terminal: off by default, on this computer itself and on the networks you tick there, and
closed again by `/rc off`, Ctrl+G or quitting. It starts no tunnel or proxy program: how
another device reaches that port is your own setup.

Commands you approve run as you and can use the network like any program you start. If you
want a hard guarantee that nothing but the model server is ever reached, restrict the
machine's outbound traffic to that server; that only fits a setup with web access off.

## License

Apache License 2.0; see [LICENSE](LICENSE) and [NOTICE](NOTICE). Keep the attribution when
you redistribute it. Parts of the prompts and a few routines are derived from Qwen Code and
Gemini CLI (Apache 2.0); [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) lists them.
