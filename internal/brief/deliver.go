package brief

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Delivery targets of `pace brief --to`.
const (
	ToStdout    = "stdout"    // print the Markdown (the default on a terminal)
	ToFile      = "file"      // open the saved brief in the default app
	ToClipboard = "clipboard" // copy the Markdown, post a notification
	ToDesktop   = "desktop"   // Claude Desktop: new Claude Code session, prompt prefilled
	ToCLI       = "cli"       // Claude Code in a terminal (claude-cli:// deep link), prompt prefilled
	ToAuto      = "auto"      // the first of desktop, cli, clipboard, file that this machine has
)

// Prompt limits of the deep links (characters of decoded prompt text), from
// the official docs: Claude Desktop truncates q to "roughly 14,000
// characters" (support.claude.com/en/articles/14729294); claude-cli://
// accepts at most 5,000 (code.claude.com/docs/en/deep-links). A brief longer
// than the limit is sent as a short prompt that points at the saved file,
// or, when it was not saved, as its first part.
const (
	DesktopPromptMax = 13500
	CLIPromptMax     = 5000
)

// Sys is what delivery needs from the machine (replaced in tests).
type Sys struct {
	GOOS string
	Home string
	// Run runs a command with stdin (nil = none) and waits.
	Run func(stdin []byte, name string, args ...string) error
	// Exists reports whether a path exists.
	Exists func(path string) bool
}

// HasDesktop: Claude Desktop is installed (it registers claude://).
func (s Sys) HasDesktop() bool {
	return s.GOOS == "darwin" && (s.Exists("/Applications/Claude.app") || s.Exists(filepath.Join(s.Home, "Applications/Claude.app")))
}

// HasCLIHandler: Claude Code registered its claude-cli:// handler (it does
// so after the first interactive session, unless disableDeepLinkRegistration).
func (s Sys) HasCLIHandler() bool {
	return s.GOOS == "darwin" && s.Exists(filepath.Join(s.Home, "Applications/Claude Code URL Handler.app"))
}

// Resolve turns auto into a concrete target for this machine.
func (s Sys) Resolve(to string) string {
	if to != ToAuto {
		return to
	}
	switch {
	case s.HasDesktop():
		return ToDesktop
	case s.HasCLIHandler():
		return ToCLI
	case s.GOOS == "darwin":
		return ToClipboard
	}
	return ToFile
}

// Prompt is the text for a deep link: the whole brief when it fits max,
// else a short prompt that points at the saved brief, else (the brief was
// not saved: --no-save, or the save failed) the brief's first part, which
// says so. The text is at most max bytes.
func Prompt(b *Brief, md string, max int) (text string, whole bool) {
	if len(md) <= max {
		return md, true
	}
	if b.Path == "" {
		head := "pace made an evidence brief for you, but it was not saved to a file, and it is longer than this link allows. Below is its first part, cut at the end. The whole brief is on the user's clipboard: ask them to paste it before you act on anything the cut part would hold (the files, how to replay, the constraints, what done looks like).\n\n"
		return cut(head+md, max), false
	}
	var w strings.Builder
	fmt.Fprintf(&w, "pace made an evidence brief for you: %s\n\n", b.Title)
	fmt.Fprintf(&w, "Read the whole brief first: %s", b.Path)
	if b.RecordsPath != "" {
		fmt.Fprintf(&w, " (the key decision log records are in %s)", b.RecordsPath)
	}
	w.WriteString(". It has the evidence, the files, how to replay, the constraints and what done looks like. Then do its task.\n\n")
	fmt.Fprintf(&w, "Task: %s\n\n", b.Task)
	if len(b.Findings) > 0 {
		w.WriteString("What the data shows:\n")
		for _, f := range b.Findings {
			fmt.Fprintf(&w, "- %s\n", f)
		}
		w.WriteString("\n")
	}
	if len(b.Constraints) > 0 {
		w.WriteString("Constraints:\n")
		for _, c := range b.Constraints {
			fmt.Fprintf(&w, "- %s\n", c)
		}
	}
	return cut(w.String(), max), false
}

// cut shortens s to at most max bytes, at a rune boundary, ending in "…".
func cut(s string, max int) string {
	if len(s) <= max {
		return s
	}
	const ell = "…"
	n := max - len(ell)
	if n < 0 {
		n = 0
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + ell
}

// esc percent-encodes for a query value with %20 for spaces (not '+',
// which a deep link handler may keep as a plus).
func esc(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

// DesktopURL opens a new Claude Code session in Claude Desktop with the
// prompt prefilled (not sent) in folder ("" = Desktop asks).
func DesktopURL(prompt, folder string) string {
	u := "claude://code/new?q=" + esc(prompt)
	if folder != "" {
		u += "&folder=" + esc(folder)
	}
	return u
}

// CLIURL opens Claude Code in a terminal with the prompt prefilled.
func CLIURL(prompt, cwd string) string {
	u := "claude-cli://open?q=" + esc(prompt)
	if cwd != "" {
		u += "&cwd=" + esc(cwd)
	}
	return u
}

// Result says how a brief was delivered.
type Result struct {
	To     string `json:"to"`
	Whole  bool   `json:"whole"` // the prompt is the whole brief (not a pointer to the file)
	Detail string `json:"detail"`
	URL    string `json:"-"`
}

// Deliver sends md (saved at b.Path) to the target. Nothing leaves the
// machine: the deep links open local apps, the clipboard is local.
func Deliver(s Sys, b *Brief, md, to, folder string) (Result, error) {
	to = s.Resolve(to)
	r := Result{To: to}
	switch to {
	case ToStdout:
		r.Whole, r.Detail = true, "printed"
		return r, nil
	case ToFile:
		if b.Path == "" {
			return r, errors.New("the brief was not saved")
		}
		if s.GOOS == "darwin" {
			if err := s.Run(nil, "/usr/bin/open", b.Path); err != nil {
				return r, err
			}
		} else if err := s.Run(nil, "xdg-open", b.Path); err != nil {
			return r, err
		}
		r.Whole, r.Detail = true, "opened "+b.Path
		return r, nil
	case ToClipboard:
		if s.GOOS != "darwin" {
			return r, errors.New("--to clipboard needs macOS (pbcopy); use --to stdout or file")
		}
		if err := s.Run([]byte(md), "/usr/bin/pbcopy"); err != nil {
			return r, err
		}
		notify(s, "pace brief copied", "Paste it into a new agent session: "+b.Title)
		r.Whole, r.Detail = true, fmt.Sprintf("copied %d characters to the clipboard", len(md))
		return r, nil
	case ToDesktop, ToCLI:
		if s.GOOS != "darwin" {
			return r, fmt.Errorf("--to %s needs macOS; use --to stdout or file", to)
		}
		max, mk, app := DesktopPromptMax, DesktopURL, "Claude Desktop (new Claude Code session)"
		if to == ToCLI {
			max, mk, app = CLIPromptMax, CLIURL, "Claude Code in a terminal"
		}
		if to == ToDesktop && !s.HasDesktop() {
			return r, errors.New("Claude Desktop is not installed (/Applications/Claude.app)")
		}
		if to == ToCLI && !s.HasCLIHandler() {
			return r, errors.New("Claude Code's claude-cli:// handler is not registered (it registers after your first interactive claude session)")
		}
		prompt, whole := Prompt(b, md, max)
		r.Whole, r.URL = whole, mk(prompt, folder)
		if err := s.Run(nil, "/usr/bin/open", r.URL); err != nil {
			return r, err
		}
		if !whole {
			// The whole brief is on the clipboard too, for pasting.
			_ = s.Run([]byte(md), "/usr/bin/pbcopy")
		}
		r.Detail = "opened " + app + " with the prompt prefilled (press Enter to send it)"
		switch {
		case !whole && b.Path == "":
			r.Detail += fmt.Sprintf("; the brief is %d characters, over the %d of the link, and was not saved, so the prompt holds its first part (the whole brief is on the clipboard)", len(md), max)
		case !whole:
			r.Detail += fmt.Sprintf("; the brief is %d characters, over the %d of the link, so the prompt points at %s (also on the clipboard)", len(md), max, b.Path)
		}
		return r, nil
	}
	return r, fmt.Errorf("unknown --to %q (want auto, desktop, cli, clipboard, file or stdout)", to)
}

func notify(s Sys, title, body string) {
	q := func(x string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(x) + `"` }
	_ = s.Run(nil, "/usr/bin/osascript", "-e", "display notification "+q(body)+" with title "+q(title))
}

// OSSys is the real machine.
func OSSys(goos string) Sys {
	home, _ := os.UserHomeDir()
	return Sys{
		GOOS: goos, Home: home,
		Exists: func(p string) bool { _, err := os.Stat(p); return err == nil },
		Run:    runCmd,
	}
}
