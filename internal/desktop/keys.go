package desktop

import (
	"fmt"
	"strings"
)

// combo is one key pressed with modifiers held, such as ctrl+s.
type combo struct {
	Mods []string `json:"mods"` // ctrl, alt, shift or super
	Key  string   `json:"key"`  // a name from keyNames, a modifier, or one printable character
}

// modNames maps what models call the modifiers to ours. super is the
// Windows key, and Command on a Mac.
var modNames = map[string]string{
	"ctrl": "ctrl", "control": "ctrl", "ctl": "ctrl",
	"alt": "alt", "option": "alt", "opt": "alt", "altgr": "alt",
	"shift": "shift",
	"super": "super", "win": "super", "windows": "super", "cmd": "super", "command": "super", "meta": "super",
}

// keyNames maps the names of keys that type no character to ours.
var keyNames = map[string]string{
	"enter": "enter", "return": "enter",
	"tab":    "tab",
	"escape": "escape", "esc": "escape",
	"backspace": "backspace", "bksp": "backspace", "back_space": "backspace",
	"delete": "delete", "del": "delete", "forwarddelete": "delete",
	"insert": "insert", "ins": "insert",
	"home": "home", "end": "end",
	"pageup": "pageup", "page_up": "pageup", "pgup": "pageup", "prior": "pageup",
	"pagedown": "pagedown", "page_down": "pagedown", "pgdn": "pagedown", "next": "pagedown",
	"up": "up", "down": "down", "left": "left", "right": "right",
	"arrowup": "up", "arrowdown": "down", "arrowleft": "left", "arrowright": "right",
	"space": "space", "spacebar": "space",
	"capslock": "capslock", "caps_lock": "capslock", "caps": "capslock",
	"printscreen": "printscreen", "print": "printscreen", "prtsc": "printscreen", "print_screen": "printscreen",
	"menu": "menu", "apps": "menu", "contextmenu": "menu",
	"plus": "+", "minus": "-",
}

// fKey says whether a name is f1 to f24.
func fKey(name string) (int, bool) {
	var n int
	if _, err := fmt.Sscanf(name, "f%d", &n); err != nil || fmt.Sprintf("f%d", n) != name || n < 1 || n > 24 {
		return 0, false
	}
	return n, true
}

// keyName returns our name for a key, or false.
func keyName(s string) (string, bool) {
	if r := []rune(s); len(r) == 1 && r[0] > ' ' && r[0] != 0x7f {
		return strings.ToLower(s), true
	}
	l := strings.ToLower(s)
	if k, ok := keyNames[l]; ok {
		return k, true
	}
	if m, ok := modNames[l]; ok {
		return m, true
	}
	if _, ok := fKey(l); ok {
		return l, true
	}
	return "", false
}

const keyHelp = "names such as enter, tab, escape, backspace, delete, up, pagedown, home, f5, a or 1, with ctrl, alt, shift or super (the Windows or Command key) before them, joined by +"

// parseKeys reads combinations such as "ctrl+s enter", separated by spaces
// or commas.
func parseKeys(s string) ([]combo, error) {
	var out []combo
	for _, field := range strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == ',' || r == '\t' || r == '\n' }) {
		c, err := parseCombo(field)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if len(out) > 50 {
		return nil, fmt.Errorf("that's %d key combinations; one call presses at most 50", len(out))
	}
	return out, nil
}

func parseCombo(field string) (combo, error) {
	var parts []string
	switch {
	case field == "+":
		parts = []string{"+"}
	case strings.HasSuffix(field, "++"):
		parts = append(strings.Split(field[:len(field)-2], "+"), "+")
	default:
		parts = strings.Split(field, "+")
	}
	var c combo
	for i, p := range parts {
		if p == "" {
			return combo{}, fmt.Errorf("%q has an empty part: use %s", field, keyHelp)
		}
		if i < len(parts)-1 {
			m, ok := modNames[strings.ToLower(p)]
			if !ok {
				return combo{}, fmt.Errorf("in %q, %q isn't a modifier: use %s", field, p, keyHelp)
			}
			c.Mods = append(c.Mods, m)
			continue
		}
		k, ok := keyName(p)
		if !ok {
			return combo{}, fmt.Errorf("%q isn't a key debbie knows: use %s; desktop_keys' text types text", p, keyHelp)
		}
		c.Key = k
	}
	return c, nil
}

// parseMods reads the keys desktop_mouse holds, such as "ctrl+shift".
func parseMods(s string) ([]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == '+' || r == ' ' || r == ',' }) {
		m, ok := modNames[strings.ToLower(p)]
		if !ok {
			return nil, fmt.Errorf("hold takes ctrl, alt, shift or super, not %q", p)
		}
		out = append(out, m)
	}
	return out, nil
}

// usShifted maps the characters typed with shift on a US keyboard to the
// key that types them, for macOS, whose key codes are places on it.
var usShifted = map[rune]rune{
	'!': '1', '@': '2', '#': '3', '$': '4', '%': '5', '^': '6', '&': '7', '*': '8', '(': '9', ')': '0',
	'_': '-', '+': '=', '{': '[', '}': ']', '|': '\\', ':': ';', '"': '\'', '<': ',', '>': '.', '?': '/', '~': '`',
}
