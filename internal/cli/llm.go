package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/fantashley/pair-tree/internal/engine"
)

// askTerminal returns where a question to the person is answered: their
// terminal, or nil when standard input or standard error isn't one (a
// pipe, a file, an agent's shell). Tests replace it.
var askTerminal = func() io.Reader {
	for _, f := range []*os.File{os.Stdin, os.Stderr} {
		if _, err := unix.IoctlGetTermios(int(f.Fd()), termiosGet); err != nil {
			return nil
		}
	}
	return os.Stdin
}

// termRisky reports whether a terminal would act on r: a control
// character (but newline and tab) or one that reorders a line.
func termRisky(r rune) bool {
	return unicode.IsControl(r) && r != '\n' && r != '\t' || r >= 0x202A && r <= 0x202E || r >= 0x2066 && r <= 0x2069
}

// termJSON returns the JSON document b, the same value, with every
// character a terminal would act on written as a \u escape. JSON escapes
// only the controls below space: DEL, the 8-bit controls and the
// characters that reorder a line it leaves as they are. Outside its
// strings JSON has none of them.
func termJSON(b []byte) []byte {
	s := strings.ToValidUTF8(string(b), "�")
	if !strings.ContainsFunc(s, termRisky) {
		return []byte(s)
	}
	var out strings.Builder
	for _, r := range s {
		if termRisky(r) {
			fmt.Fprintf(&out, `\u%04x`, r)
			continue
		}
		out.WriteRune(r)
	}
	return []byte(out.String())
}

// termText makes text from outside safe to print: control characters
// (but newlines and tabs) and the characters that reorder a line are
// escaped as Go quotes them, so nothing in it moves the cursor, hides
// text or sets the terminal's title.
func termText(s string) string {
	s = strings.ToValidUTF8(s, "�")
	if !strings.ContainsFunc(s, termRisky) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if termRisky(r) {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func commandLine(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = a
		if a == "" || strings.ContainsFunc(a, func(r rune) bool {
			return !(unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_./=:,@+", r))
		}) {
			q[i] = shellQuote(a)
		}
	}
	return termText(strings.Join(q, " "))
}

func (a *app) llmCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "llm",
		Short: "Choose the command a project's conversations may be sent to for summaries and answers",
		Long: `Commands that need a language model (pair-tree thread show --format
summarize or highlights, pair-tree thread ask) hand a request to a
command you choose, per project, on this machine. Pairtree knows no model and no provider: the
command reads the request (JSON) on its standard input and prints the
answer on its standard output. It can be a local model's command line,
an agent's command line in a mode that only prints text and runs no
tools, or a script of yours that calls a hosted model with your key.

A project has no provider until you set one, so nothing is ever sent
before that. The setting lives in PairDB on this machine (llm.json); it
is never pushed to a remote, and nothing in a repository can set or
change it.

Whatever the command does with the request, and where it sends it, is
the command's doing: choose one you trust with the project's recorded
conversations, which can hold pasted code, logs and secrets.`,
	}
	cmd.AddCommand(a.llmSetCommand(), a.llmShowCommand(), a.llmUnsetCommand())
	return cmd
}

// llmProject resolves --project for the llm commands: the project of
// the current folder by default.
func (a *app) llmProject(cmd *cobra.Command, ref string) (string, error) {
	if ref == "" {
		ref = "."
	}
	return a.projectRef(cmd, ref)
}

func (a *app) llmSetCommand() *cobra.Command {
	var project, name string
	cmd := &cobra.Command{
		Use:   "set [--project REF] --name NAME -- EXECUTABLE [ARGS…]",
		Short: "Set the command a project's requests are handed to",
		Long: `Make EXECUTABLE with ARGS the model provider of the project (the
current folder's, or --project: a project ID or a folder in a clone),
replacing the one it had. NAME is what you call it: it is shown before
anything is sent.

EXECUTABLE is found now, in $PATH when it has no slash, and stored as
an absolute path, so what runs later is the file named here. Neither
it nor the file a link leads to may be inside a checkout or a Git or jj
repository, where an update could replace it; that is checked again
each time it runs. Its arguments, and whatever it loads when it runs,
are part of what you trust. It is run directly, without a shell, in an
empty temporary folder, with the request on its standard input.

The command is stored in PairDB (llm.json, readable by you only) and
shown by llm show and before each request: keep keys and tokens out of
ARGS, in the command's own configuration or environment.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := a.llmProject(cmd, project)
			if err != nil {
				return err
			}
			p, err := a.eng.SetLLMProvider(cmd.Context(), id, name, args)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(llmShown{Project: id, Provider: p})
			}
			_, err = fmt.Fprintf(a.stdout, "project %s: %s: %s\n", id, printable(p.Name), commandLine(p.Argv))
			return err
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "the project: an ID or a folder in a clone (default: the current folder's)")
	cmd.Flags().StringVar(&name, "name", "", "what to call the provider")
	cmd.MarkFlagRequired("name")
	return cmd
}

type llmShown struct {
	Project  string              `json:"project"`
	Provider *engine.LLMProvider `json:"provider"`
}

func (a *app) llmShowCommand() *cobra.Command {
	var project string
	var all bool
	cmd := &cobra.Command{
		Use:   "show [--project REF|--all]",
		Short: "Show a project's model provider, or every project's",
		Args:  cobra.NoArgs,
		// It only reads PairDB, and opens it so.
		Annotations: map[string]string{opensStore: "yes"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.openReadOnly(); err != nil {
				return err
			}
			var shown []llmShown
			if all {
				if project != "" {
					return errors.New("--all is every project: give it without --project")
				}
				ps, err := a.eng.LLMProviders()
				if err != nil {
					return err
				}
				for id, p := range ps {
					shown = append(shown, llmShown{id, &p})
				}
				sort.Slice(shown, func(i, j int) bool { return shown[i].Project < shown[j].Project })
			} else {
				id, err := a.llmProject(cmd, project)
				if err != nil {
					return err
				}
				p, err := a.eng.LLMProviderOf(id)
				if err != nil && !errors.Is(err, engine.ErrNoLLM) {
					return err
				}
				shown = []llmShown{{id, p}}
			}
			if a.json {
				if !all {
					return a.printJSON(shown[0])
				}
				if shown == nil {
					shown = []llmShown{}
				}
				return a.printJSON(shown)
			}
			var b strings.Builder
			for _, s := range shown {
				if s.Provider == nil {
					fmt.Fprintf(&b, "project %s: no model provider (pair-tree llm set --name NAME -- EXECUTABLE [ARGS…])\n", s.Project)
					continue
				}
				fmt.Fprintf(&b, "project %s: %s: %s\n", s.Project, printable(s.Provider.Name), commandLine(s.Provider.Argv))
			}
			_, err := io.WriteString(a.stdout, b.String())
			return err
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "the project: an ID or a folder in a clone (default: the current folder's)")
	cmd.Flags().BoolVar(&all, "all", false, "every project that has one")
	return cmd
}

func (a *app) llmUnsetCommand() *cobra.Command {
	var project string
	cmd := &cobra.Command{
		Use:   "unset [--project REF]",
		Short: "Remove a project's model provider",
		Long: `Remove the project's model provider: nothing of the project is sent
anywhere until one is set again. A project ID is taken as written, so
the entry of a project a join dropped can be removed too.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if project == "" {
				project = "."
			}
			id, err := a.rawProjectRef(cmd, project)
			if err != nil {
				return err
			}
			had, err := a.eng.UnsetLLMProvider(cmd.Context(), id)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(map[string]any{"project": id, "removed": had})
			}
			if !had {
				_, err = fmt.Fprintf(a.stdout, "project %s had no model provider\n", id)
				return err
			}
			_, err = fmt.Fprintf(a.stdout, "project %s: model provider removed\n", id)
			return err
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "the project: an ID or a folder in a clone (default: the current folder's)")
	return cmd
}

// modelFlags are thread show's flags for the formats a model writes.
type modelFlags struct {
	preview, send bool
	project       string
	maxBytes      int
	excerptBytes  int
	timeout       time.Duration
}

// add defines the flags; of names the formats they go with, for a
// command that has others, and project says what --project is.
func (f *modelFlags) add(cmd *cobra.Command, of, project string) {
	cmd.Flags().BoolVar(&f.preview, "preview", false, of+"print the request and send nothing")
	cmd.Flags().BoolVar(&f.send, "send", false, of+"send the request without asking")
	cmd.Flags().StringVar(&f.project, "project", "", of+project)
	cmd.Flags().IntVar(&f.maxBytes, "max-bytes", 0, fmt.Sprintf("%sthe request's size limit (default %d, at most %d)", of, engine.LLMDefaultBytes, engine.LLMMaxBytes))
	cmd.Flags().IntVar(&f.excerptBytes, "excerpt-bytes", 0, fmt.Sprintf("%show much of each message is sent (default %d)", of, engine.LLMDefaultExcerpt))
	cmd.Flags().DurationVar(&f.timeout, "timeout", 0, fmt.Sprintf("%show long the provider's command may run (default %s)", of, engine.LLMDefaultTimeout))
}

// set reports which of the flags were given, for a format that takes
// none.
func (f *modelFlags) set(cmd *cobra.Command) string {
	for _, n := range []string{"preview", "send", "project", "max-bytes", "excerpt-bytes", "timeout"} {
		if cmd.Flags().Changed(n) {
			return "--" + n
		}
	}
	return ""
}

// threadProvider picks the provider for a request about a thread: the
// one of the thread's project, or of the one --project names among its
// projects, or of the current folder's among them.
func (a *app) threadProvider(cmd *cobra.Command, thread, ref string) (string, *engine.LLMProvider, error) {
	projects, err := a.eng.ThreadProjects(thread)
	if err != nil {
		return "", nil, err
	}
	var id string
	switch {
	case ref != "":
		if id, err = a.projectRef(cmd, ref); err != nil {
			return "", nil, err
		}
		if !slices.Contains(projects, id) {
			return "", nil, fmt.Errorf("thread %s isn't project %s's: it owned or attached no worktree of it", thread, id)
		}
	case len(projects) == 0:
		return "", nil, fmt.Errorf("thread %s has had no worktree, so it is no project's and has no model provider", thread)
	case len(projects) == 1:
		id = projects[0]
	default:
		here, err := a.eng.ProjectOfFolder(cmd.Context(), ".")
		if err != nil || !slices.Contains(projects, here) {
			return "", nil, fmt.Errorf("thread %s had worktrees of several projects (%s): --project REF says whose provider to use", thread, strings.Join(projects, ", "))
		}
		id = here
	}
	p, err := a.eng.LLMProviderOf(id)
	return id, p, err
}

// modelResult is what a model-backed command prints as JSON.
type modelResult struct {
	Thread   string             `json:"thread,omitempty"`
	Kind     string             `json:"kind"`
	Project  string             `json:"project"`
	Provider string             `json:"provider"`
	Coverage engine.LLMCoverage `json:"coverage"`
	Bytes    int                `json:"request_bytes"`
	Answer   *engine.LLMAnswer  `json:"answer"`
}

// modelRun is a request on its way to a provider.
type modelRun struct {
	req *engine.LLMRequest
	// what describes the request in a line: its size and what it holds.
	what string
	// part says the request holds only part of what was asked about,
	// which is said again under the answer.
	part string
	// provider picks the project and its provider; check, if set, is
	// what a preview still verifies.
	provider func() (string, *engine.LLMProvider, error)
	thread   string
}

// showModel is thread show --format summarize|highlights: it builds the
// request about the thread and sends it (sendModel).
func (a *app) showModel(cmd *cobra.Command, thread, kind string, from, to int64, f *modelFlags) error {
	if to == 1<<62 {
		to = 0
	}
	req, err := a.eng.ThreadLLMRequest(cmd.Context(), thread, engine.LLMRequestOptions{Kind: kind, From: from, To: to, MaxBytes: f.maxBytes, ExcerptBytes: f.excerptBytes})
	if err != nil {
		return err
	}
	c := req.Coverage
	r := modelRun{req: req, thread: thread, provider: func() (string, *engine.LLMProvider, error) { return a.threadProvider(cmd, thread, f.project) }}
	r.what = fmt.Sprintf("%d bytes: %d of thread %s's %d %s", len(req.Bytes), c.Sent, thread, c.Messages, plural(c.Messages, "message", "messages"))
	if c.Sent < c.Messages {
		r.what = fmt.Sprintf("%d bytes: the latest %d of thread %s's %d messages", len(req.Bytes), c.Sent, thread, c.Messages)
	}
	if c.Clipped > 0 {
		r.what += fmt.Sprintf(", %d cut short", c.Clipped)
	}
	if c.Sent < c.Messages || c.Clipped > 0 {
		r.part = "written from part of the conversation"
	}
	return a.sendModel(cmd, f, r)
}

// sendModel shows a request (--preview) or has the person approve it,
// hands it to the project's provider and prints the answer.
func (a *app) sendModel(cmd *cobra.Command, f *modelFlags, r modelRun) error {
	if f.preview && f.send {
		return errors.New("--preview sends nothing and --send sends without asking: give one")
	}
	req := r.req
	if f.preview {
		// A project named for nothing is still a mistake to say.
		if f.project != "" {
			if _, _, err := r.provider(); err != nil && !errors.Is(err, engine.ErrNoLLM) {
				return err
			}
		}
		if _, err := a.stdout.Write(req.Bytes); err != nil {
			return err
		}
		a.diag("%s; nothing was sent", r.what)
		return nil
	}
	project, p, err := r.provider()
	if err != nil {
		if errors.Is(err, engine.ErrNoLLM) {
			return fmt.Errorf("%w; --preview prints the request without one", err)
		}
		return err
	}
	to := fmt.Sprintf("%s (%s)", printable(p.Name), commandLine(p.Argv))
	if !f.send {
		in := askTerminal()
		if in == nil {
			return errors.New("not a terminal, so nobody can approve what is sent: --preview prints the request, --send sends it")
		}
		// Shown as the same JSON with nothing a terminal acts on.
		if _, err := a.stderr.Write(termJSON(req.Bytes)); err != nil {
			return err
		}
		fmt.Fprintf(a.stderr, "%s\nSend this to %s? [y/N] ", r.what, to)
		line, _ := bufio.NewReader(in).ReadString('\n')
		if ans := strings.ToLower(strings.TrimSpace(line)); ans != "y" && ans != "yes" {
			return errors.New("not sent")
		}
	} else {
		a.diag("sending %s to %s", r.what, to)
	}
	ans, err := a.eng.AskLLM(cmd.Context(), p, req, f.timeout)
	if ans != nil && ans.Stderr != "" {
		io.WriteString(a.stderr, withNewline(termText(ans.Stderr)))
		if ans.StderrTruncated {
			a.diag("(the command wrote more to its standard error: only the first %d bytes are shown)", engine.LLMStderrBytes)
		}
	}
	if err != nil {
		return err
	}
	if a.json {
		ans.Text = termText(ans.Text)
		ans.Stderr = termText(ans.Stderr)
		res := modelResult{Thread: r.thread, Kind: req.Task.Kind, Project: project, Provider: p.Name, Coverage: req.Coverage, Bytes: len(req.Bytes), Answer: ans}
		if err := a.printJSON(res); err != nil {
			return err
		}
	} else if _, err := io.WriteString(a.stdout, withNewline(termText(ans.Text))); err != nil {
		return err
	}
	if ans.Truncated {
		a.diag("the answer was longer than %d bytes: the rest was dropped", engine.LLMAnswerBytes)
	}
	if r.part != "" {
		a.diag("%s (%s)", r.part, r.what)
	}
	for _, u := range ans.Unknown {
		a.diag("the answer cites %s, which was not among the messages sent", u)
	}
	for _, s := range req.Sources {
		if strings.Contains(ans.Text, s.Ref) {
			a.diag("check a citation THREAD#EVENT with: pair-tree thread show THREAD --messages EVENT")
			break
		}
	}
	return nil
}

func (a *app) threadAskCommand() *cobra.Command {
	var f modelFlags
	var terms string
	var threads []string
	var maxThreads int
	cmd := &cobra.Command{
		Use:   "ask QUESTION [--project REF] [--thread T]… [--terms WORDS] [--preview|--send]",
		Short: "Answer a question from a project's recorded conversations, by a language model",
		Long: `Answer QUESTION from what was said in the threads of a project: the
current folder's, or --project (a project ID or a folder in a clone).

The search is done here, without a model: the question's significant
words (or --terms, a list of words of your choosing) are looked for in
the messages, by the person and by agents, of the project's threads
that aren't archived (--thread limits it to the threads named). The
messages holding the most of the words come first, the most recent
first among equals; each is taken with the message before and after
it, from at most --threads threads, until the request is full. With
nothing found, the command says so and sends nothing.

What is found goes, as a request, to the command you chose for the
project on this machine (pair-tree llm set), under the rules of thread
show --format summarize: only message text, each excerpt cut to
--excerpt-bytes around the word found; --preview prints the exact
request and sends nothing; otherwise you are shown it and asked, or
give --send where nobody can be asked. The answer is printed as text,
the THREAD#EVENT it cites are checked against what was sent, and
nothing is stored.`,
		Args:        cobra.MinimumNArgs(1),
		Annotations: map[string]string{opensStore: "yes"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.openReadOnly(); err != nil {
				return err
			}
			var project string
			var err error
			if f.project != "" {
				project, err = a.projectRef(cmd, f.project)
			} else if project, err = a.eng.ProjectOfFolder(cmd.Context(), "."); err != nil {
				err = fmt.Errorf("the current folder is in no project (%w): run it in a clone, or name the project with --project", err)
			}
			if err != nil {
				return err
			}
			opts := engine.AskOptions{Project: project, Question: strings.Join(args, " "), Threads: threads, MaxThreads: maxThreads, MaxBytes: f.maxBytes, ExcerptBytes: f.excerptBytes}
			if cmd.Flags().Changed("terms") {
				opts.Terms = strings.FieldsFunc(terms, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
				if len(opts.Terms) == 0 {
					return errors.New("--terms: give the words to search by")
				}
			}
			if cmd.Flags().Changed("threads") && maxThreads < 1 {
				return errors.New("--threads: at least 1")
			}
			req, err := a.eng.AskLLMRequest(cmd.Context(), opts)
			if err != nil {
				return err
			}
			c := req.Coverage
			from := map[string]bool{}
			for _, s := range req.Sources {
				id, _, _ := strings.Cut(s.Ref, "#")
				from[id] = true
			}
			r := modelRun{req: req, provider: func() (string, *engine.LLMProvider, error) {
				p, err := a.eng.LLMProviderOf(project)
				return project, p, err
			}}
			r.what = fmt.Sprintf("%d bytes: %d %s from %d of project %s's %d %s, found by: %s", len(req.Bytes), c.Sent, plural(c.Sent, "excerpt", "excerpts"),
				len(from), project, c.Threads, plural(c.Threads, "thread", "threads"), printable(strings.Join(c.Terms, " ")))
			if c.Clipped > 0 {
				r.what += fmt.Sprintf(", %d cut short", c.Clipped)
			}
			r.part = "answered from what a search found, not from every conversation"
			// --project is the project searched, checked above.
			f.project = ""
			return a.sendModel(cmd, &f, r)
		},
	}
	f.add(cmd, "", "the project whose threads are searched: an ID or a folder in a clone (default: the current folder's)")
	cmd.Flags().StringVar(&terms, "terms", "", "the words to search by, instead of the question's")
	cmd.Flags().StringArrayVar(&threads, "thread", nil, "search only this thread (may be repeated)")
	cmd.Flags().IntVar(&maxThreads, "threads", 0, fmt.Sprintf("how many threads the excerpts may come from (default %d)", engine.DefaultAskThreads))
	return cmd
}
