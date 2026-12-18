package cli

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
	"github.com/fantashley/pair-tree/internal/web"
)

func (a *app) serveCommand() *cobra.Command {
	var addr string
	var open bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Browse the recorded history in a web browser, read-only",
		Long: `Serve a local, read-only web UI over PairDB: a project's files with
who wrote each line (which agent or person, which model), and behind
each run of lines the prompt that asked for it, the agent's reply and
what else that turn changed; and each thread's conversation with the
edits of every turn.

It prints the URL to open, which contains a token that every request
must carry, and serves until interrupted (Ctrl-C). It listens on this
machine only (127.0.0.1), changes nothing in PairDB, and makes no
request to anywhere else.`,
		Args:        cobra.NoArgs,
		Annotations: map[string]string{opensStore: "yes"},
		RunE: func(cmd *cobra.Command, args []string) error {
			home, err := store.DefaultHome()
			if err != nil {
				return err
			}
			s, err := store.OpenReadOnly(home)
			if err != nil {
				return err
			}
			// A plain engine: no automatic push or pull, no pull recovery.
			eng := engine.New(s)
			ln, err := web.Listen(addr)
			if err != nil {
				return err
			}
			defer ln.Close()
			token, err := web.NewToken()
			if err != nil {
				return err
			}
			srv, err := web.New(eng, ln.Addr(), token)
			if err != nil {
				return err
			}
			fmt.Fprintln(a.stdout, srv.URL())
			a.diag("serving %s read-only; Ctrl-C stops it", home)
			// Serve first: a browser that stays in the foreground (a
			// terminal's) loads the page while its opener still runs.
			hs := srv.HTTPServer()
			done := make(chan error, 1)
			go func() { done <- hs.Serve(ln) }()
			if open {
				// The opener's failure is said only while serving: never
				// after the command returned.
				var mu sync.Mutex
				serving := true
				defer func() {
					mu.Lock()
					serving = false
					mu.Unlock()
				}()
				cleanup, err := openBrowser(srv.URL(), func(err error) {
					mu.Lock()
					defer mu.Unlock()
					if serving {
						a.diag("warning: the browser's opener failed (%v): open the URL above", err)
					}
				})
				if err != nil {
					a.diag("warning: couldn't open a browser (%v): open the URL above", err)
				}
				defer cleanup()
			}
			select {
			case err := <-done:
				return err
			case <-cmd.Context().Done():
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := hs.Shutdown(ctx); err != nil {
				hs.Close()
			}
			if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:0", "the loopback address and port to listen on (port 0: any free one)")
	cmd.Flags().BoolVar(&open, "open", false, "open the URL in a browser")
	return cmd
}

// openBrowser opens url in the person's browser. The URL holds the
// token, and a program's arguments can be read by the machine's other
// users, so the opener is given a private file that redirects to it,
// never the URL itself.
// It starts the opener and returns: failed is called if the opener
// later exits with an error. cleanup removes the file.
func openBrowser(url string, failed func(error)) (cleanup func(), err error) {
	cleanup = func() {}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	if _, err := exec.LookPath(opener); err != nil {
		return cleanup, err
	}
	f, err := os.CreateTemp("", "pair-tree-open-*.html") // mode 0600
	if err != nil {
		return cleanup, err
	}
	// The browser reads the file after the opener starts: it is removed
	// a while later, or when the server stops.
	var once sync.Once
	cleanup = func() { once.Do(func() { os.Remove(f.Name()) }) }
	page := `<!doctype html><meta charset="utf-8"><meta name="referrer" content="no-referrer"><meta http-equiv="refresh" content="0;url=` +
		html.EscapeString(url) + `"><title>Pairtree</title><a href="` + html.EscapeString(url) + `">Open Pairtree</a>` + "\n"
	_, werr := f.WriteString(page)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		cleanup()
		return func() {}, werr
	}
	c := exec.Command(opener, f.Name())
	if err := c.Start(); err != nil {
		cleanup()
		return func() {}, err
	}
	time.AfterFunc(30*time.Second, cleanup)
	// Reaped whenever it ends; the server doesn't wait for it, and
	// leaves it running when it stops.
	go func() {
		if err := c.Wait(); err != nil {
			failed(err)
		}
	}()
	return cleanup, nil
}
