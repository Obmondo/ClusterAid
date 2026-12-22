// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

// Package githubapp logs in to github.com as the clusteraid GitHub App, then adds deploy keys and
// opens and merges pull requests with the user's token. See docs/architecture/github-app-login.md.
package githubapp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/charmbracelet/lipgloss"
	"github.com/pkg/browser"
	"golang.org/x/oauth2"
	"golang.org/x/term"

	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// Release builds set these with -ldflags -X. A build without ClientID never logs in, and every
// caller falls back to the manual steps. There's no client secret: the device code doesn't need one.
var (
	ClientID string
	AppSlug  = "clusteraid"
)

// disabled is set when general.yaml turns the app off. Every call then acts as in a build without it.
var disabled atomic.Bool

// Disable turns the app off for the rest of the run, as git.disableGitHubApp asks.
func Disable() {
	disabled.Store(true)
}

var (
	// ErrNotConfigured means the build has no client ID, or general.yaml turns the app off, so the
	// caller falls back to the manual steps.
	ErrNotConfigured = errors.New("this clusteraid build has no GitHub App")
	// ErrNoLogin means a GitHub login failed or was skipped earlier in this run. clusteraid doesn't
	// ask again, and the caller falls back to the manual steps without a second warning.
	ErrNoLogin = errors.New("no GitHub login in this run")
)

// The browser's own output, like Chrome's "Opening in existing browser session.", would land in the
// terminal under a box and throw off its erase. nil is /dev/null: an io.Writer would make exec
// create a pipe, and a browser the opener starts keeps it open until it exits.
func init() {
	browser.Stdout, browser.Stderr = nil, nil
}

// openURL opens url without waiting: xdg-open can run as long as the browser it starts.
func openURL(url string) error {
	go func() { _ = browser.OpenURL(url) }()
	return nil
}

// terminalHere is true when someone can read the login code and answer it.
func terminalHere() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd())) //nolint:gosec // G115: file descriptors fit an int.
}

// webURL is GitHub's web address. The e2e tests point it, and apiBaseURL, at a fake GitHub with
// -ldflags -X; the unit tests swap the rest.
var (
	webURL       = "https://github.com"
	openBrowser  = openURL
	oldTokenFile = defaultOldTokenFile
	hasTerminal  = terminalHere
)

var (
	tokenMu sync.Mutex
	// current is this run's login, kept in memory only: nothing on disk can leak it after the run.
	current *oauth2.Token
	// noLogin is set when a login fails or Ctrl+C skips it, so one run asks once.
	noLogin bool
	// oldTokenRemoved makes a run look for an older clusteraid's saved login once.
	oldTokenRemoved sync.Once
)

// oauthConfig reads webURL when it's called: an endpoint built at init time could be folded into the
// binary before -X sets webURL.
func oauthConfig() *oauth2.Config {
	return &oauth2.Config{
		ClientID: ClientID,
		Endpoint: oauth2.Endpoint{
			TokenURL:      webURL + "/login/oauth/access_token",
			DeviceAuthURL: webURL + "/login/device/code",
			AuthStyle:     oauth2.AuthStyleInParams,
		},
	}
}

// Token returns this run's GitHub login, and logs in on the first call, or when GitHub no longer
// takes the token. A run logs in at most once. When the app expires user tokens, the token source
// refreshes this one, which needs no client secret for a device code login.
func Token(ctx context.Context) (string, error) {
	oldTokenRemoved.Do(func() { removeOldToken(ctx) })
	if ClientID == "" || disabled.Load() {
		return "", ErrNotConfigured
	}
	tokenMu.Lock()
	defer tokenMu.Unlock()
	if noLogin {
		return "", ErrNoLogin
	}

	if current != nil {
		fresh, err := oauthConfig().TokenSource(ctx, current).Token()
		if err == nil {
			current = fresh
			return fresh.AccessToken, nil
		}
		slog.InfoContext(ctx, "The GitHub login no longer works, logging in again", slog.Any("error", err))
	}

	// Without a terminal, like in CI, nobody can enter the code: the run goes on with the manual steps.
	if !hasTerminal() {
		noLogin = true
		return "", fmt.Errorf("%w: no terminal to log in on", ErrNoLogin)
	}

	// Ctrl+C during the login skips GitHub for this run, so a command without its own Ctrl+C handling,
	// like bootstrap, goes on with the manual steps instead of ending.
	loginCtx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	fresh, err := deviceLogin(loginCtx)
	if err != nil {
		noLogin = true
		if loginCtx.Err() != nil && ctx.Err() == nil {
			return "", fmt.Errorf("%w: skipped", ErrNoLogin)
		}
		return "", err
	}
	current = fresh
	return fresh.AccessToken, nil
}

// forgetToken drops a token GitHub refused, so the next Token call logs in again.
func forgetToken() {
	tokenMu.Lock()
	defer tokenMu.Unlock()
	current = nil
}

// removeOldToken deletes the login clusteraid v0.34 and older kept in a file, as logins now last
// one run.
func removeOldToken(ctx context.Context) {
	path, err := oldTokenFile()
	if err != nil {
		return
	}
	if err := os.Remove(path); err == nil {
		slog.InfoContext(ctx, "Deleted the GitHub login an older clusteraid saved: a login now lasts one run",
			slog.String("path", path))
	}
}

// browserHere is true when a browser opened here is one the user can see: not over SSH, and on Linux,
// with a desktop to open it in. Without one, xdg-open falls back to a text browser in this very
// terminal.
func browserHere() bool {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
		return false
	}
	if runtime.GOOS == "linux" {
		return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
	}
	return true
}

// deviceLogin is the only login: the user enters a short code on GitHub. It needs no client secret
// and no listener here, so it works the same on a laptop, over SSH and in a container.
func deviceLogin(ctx context.Context) (*oauth2.Token, error) {
	cfg := oauthConfig()
	device, err := cfg.DeviceAuth(ctx)
	if err != nil {
		return nil, fmt.Errorf("asking GitHub for a login code: %w", err)
	}

	var token *oauth2.Token
	err = withBox(ctx, ActionBox("Log in to GitHub", device.VerificationURI,
		"Open the link below on any machine and enter this code:",
		"",
		"   "+codeStyle.Render(device.UserCode),
		"",
		hintStyle.Render("clusteraid needs this to add deploy keys and open pull requests. It keeps the login"),
		hintStyle.Render("only while it runs, and saves nothing.  •  Ctrl+C to stop"),
	), "Logged in to GitHub", func(ctx context.Context) error {
		OpenInBrowser(device.VerificationURI)
		token, err = cfg.DeviceAccessToken(ctx, device)
		return err
	})
	return token, err
}

// withBox shows the box while wait runs, with the progress bar paused. When wait succeeds, the box
// goes and done takes its place as a ✓ line. On failure the box stays, for context.
func withBox(ctx context.Context, box, done string, wait func(context.Context) error) error {
	bar := progress.FromCtx(ctx)
	bar.PauseForInput()
	defer bar.Resume()

	block := box + "\n"
	fmt.Fprint(os.Stderr, block)
	if err := wait(ctx); err != nil {
		return err
	}
	progress.EraseBlock(block)
	fmt.Fprintln(os.Stderr, "  "+doneStyle.Render("✓")+" "+done)
	return nil
}

var (
	doneStyle  = lipgloss.NewStyle().Foreground(ui.Success)
	titleStyle = lipgloss.NewStyle().Bold(true)
	hintStyle  = lipgloss.NewStyle().Faint(true)
	// codeStyle makes the login code stand out on its own line. Double-click selects it whole.
	codeStyle = lipgloss.NewStyle().Bold(true).Reverse(true).Padding(0, 2)
	linkStyle = lipgloss.NewStyle().Foreground(ui.LinkColour).Underline(true)
)

// ActionBox says what to do in a box, with the link on its own line under it. The box wraps to the
// terminal, and a wrapped link no longer opens on click.
func ActionBox(title, link string, lines ...string) string {
	return ActionBoxLinks(title, []string{link}, lines...)
}

// ActionBoxLinks is ActionBox with several links, each on its own line under the box, numbered when
// there's more than one.
func ActionBoxLinks(title string, links []string, lines ...string) string {
	box := ui.RenderBox(titleStyle.Render(title), ui.Accent, lines...)
	for i, link := range links {
		prefix := ""
		if len(links) > 1 {
			prefix = fmt.Sprintf("%d. ", i+1)
		}
		box += "\n" + prefix + linkStyle.Render(link)
	}
	return box
}

func defaultOldTokenFile() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "clusteraid", "github-token.json"), nil
}
