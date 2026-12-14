package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/remote"
)

func (a *app) remoteCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remote",
		Short: "Carry PairDB's history to and from a remote",
		Long: `A remote holds a copy of PairDB's history (threads, worktrees and the
file contents they name) outside this machine, so it can be carried to
another one: push publishes local history, pull brings the remote's in.
It is a PairDB remote, not a Git remote.

A remote is a folder, on this machine or a shared or network file
system, or a Google Cloud Storage bucket (or a prefix in one), reached
with Application Default Credentials or a credentials file of its own.
Its objects are written once and
never changed (remote gc removes those nothing can name any more);
numbered generations order the changes. Two machines that both record in
the same thread or worktree between a push and a pull diverge: pull
refuses, naming what diverged, and both histories stay as they were.
See docs/DESIGN.md, "Remotes".`,
	}
	cmd.AddCommand(a.remoteAddCommand(), a.remoteListCommand(), a.remoteRemoveCommand(), a.remoteProjectsCommand(),
		a.remoteCredentialsCommand(), a.remoteGCSCommand(), a.remotePushCommand(), a.remotePullCommand(), a.remoteStatusCommand(), a.remoteDeleteCommand(), a.remoteGCCommand(), a.remoteCompactCommand(), a.remoteTrimCommand(), a.remotePublishJoinCommand(), a.remoteAutoCommand(), a.remoteMaintainCommand(), a.remoteAutoRunCommand())
	return cmd
}

func (a *app) remoteAddCommand() *cobra.Command {
	var kind, creds, endpoint, userProject string
	var allowToken bool
	var only []string
	cmd := &cobra.Command{
		Use:   "add NAME DIR|gs://BUCKET[/PREFIX] [--only-project REF]... [--credentials FILE] [--endpoint URL [--allow-token-to-endpoint]] [--user-project ID]",
		Short: "Add a folder or Google Cloud Storage remote",
		Long: `Add a remote named NAME.

With DIR, a folder remote: a missing or empty folder becomes a remote; a
folder that is one already (another machine's, on a shared file system)
is used as it is; any other folder is refused.

With gs://BUCKET[/PREFIX], a Google Cloud Storage remote in an existing
bucket: a prefix with no objects under it becomes a remote; one that is
a remote already is used as it is; one holding other objects is refused.
Credentials are Application Default Credentials (gcloud auth
application-default login, GOOGLE_APPLICATION_CREDENTIALS, or the
metadata server), or with --credentials FILE a credentials file of the
remote's own, which every use of the remote reads instead (change it
with pair-tree remote credentials). PairDB keeps only the file's path,
never credentials; the principal needs to create, read and list
objects in the bucket.

--endpoint URL reaches a GCS remote through another endpoint (a
regional endpoint, storage.LOCATION.rep.googleapis.com, or a Private
Service Connect one, storage-NAME.p.googleapis.com); any other origin
gets the remote's OAuth tokens only with --allow-token-to-endpoint.
--user-project ID bills the remote's requests to that project, as a
requester-pays bucket needs. Change them with pair-tree remote gcs.

The kind follows from the target; --kind, if given, must agree.

--only-project REF (repeatable; a project ID or a folder in a clone of
it) limits the remote to those projects: no push sends, and no pull
takes, another project's history, nor a thread tied to another project.
The list is kept on this machine only; change it with pair-tree remote
projects.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if got := engine.RemoteKindOf(args[1]); kind != "" && kind != got {
				switch kind {
				case engine.RemoteKindGCS:
					return fmt.Errorf("--kind gcs needs a gs://BUCKET[/PREFIX] URL, not %q", args[1])
				case engine.RemoteKindFolder:
					return fmt.Errorf("--kind folder needs a folder, not %q (write ./%s for a folder of that name)", args[1], args[1])
				default:
					return fmt.Errorf("unknown --kind %q (folder or gcs)", kind)
				}
			}
			projects, err := a.projectRefs(cmd, only)
			if err != nil {
				return err
			}
			var path string
			if cmd.Flags().Changed("credentials") {
				if path, err = credentialsPath(creds); err != nil {
					return err
				}
			}
			c, err := a.eng.RemoteAddWith(cmd.Context(), args[0], args[1], engine.RemoteAddOptions{Only: projects, Credentials: path,
				Endpoint: endpoint, AllowTokenToEndpoint: allowToken, UserProject: userProject})
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(c)
			}
			fmt.Fprintf(a.stdout, "added remote %s at %s\n", c.Name, c.Location())
			if len(c.Projects) > 0 {
				fmt.Fprintf(a.stdout, "limited to %s\n", strings.Join(c.Projects, ", "))
			}
			if c.CredentialsFile != "" {
				fmt.Fprintf(a.stdout, "credentials: %s\n", c.CredentialsFile)
			}
			for _, l := range gcsSettingsLines(c) {
				fmt.Fprintln(a.stdout, l)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "the kind of remote: folder or gcs")
	cmd.Flags().StringVar(&creds, "credentials", "", "a GCS remote's own credentials `FILE`, instead of Application Default Credentials")
	gcsSettingsFlags(cmd, &endpoint, &allowToken, &userProject)
	cmd.Flags().StringArrayVar(&only, "only-project", nil, "limit the remote to a project (`REF`: an ID or a folder); repeatable")
	return cmd
}

// projectRefs resolves a list of --only-project values.
func (a *app) projectRefs(cmd *cobra.Command, refs []string) ([]string, error) {
	var out []string
	for _, ref := range refs {
		id, err := a.projectRef(cmd, ref)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

func (a *app) remoteProjectsCommand() *cobra.Command {
	var only []string
	var opts engine.RemoteProjectsOptions
	cmd := &cobra.Command{
		Use:   "projects NAME [--only-project REF]... [--unrestricted] [--discard-intent]",
		Short: "Show or change the projects a remote is limited to",
		Long: `With no flag, print the projects the remote NAME is limited to.

--only-project REF (repeatable; a project ID or a folder in a clone of
it) replaces the list; --unrestricted removes it, so the remote takes
every project's history again. A restricted remote's push and pull carry
only the listed projects' worktrees and commit aliases, and the threads
tied to them alone (see docs/DESIGN.md, "Restricted remotes").

The change waits for a push or pull of the remote in flight, and refuses
while an interrupted pull from it is unfinished (run pair-tree remote
pull). An interrupted push, planned under the old list, refuses it too,
unless --discard-intent: then the push is recorded if its generation is
on the remote already, else dropped, publishing nothing (what it had
uploaded stays on the remote, unused).

Narrowing the list deletes nothing, here or on the remote; it turns off
the automatic push and pull of the projects it drops (pair-tree remote
auto sets one up again).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if len(only) == 0 && !opts.Unrestricted {
				if opts.DiscardIntent {
					return errors.New("--discard-intent goes with a change: --only-project or --unrestricted")
				}
				c, err := a.eng.Remote(name)
				if err != nil {
					return err
				}
				if a.json {
					return a.printJSON(map[string]any{"remote": name, "projects": c.Projects})
				}
				if len(c.Projects) == 0 {
					fmt.Fprintf(a.stdout, "remote %s is unrestricted\n", name)
				}
				for _, p := range c.Projects {
					fmt.Fprintln(a.stdout, p)
				}
				return nil
			}
			if len(only) > 0 && opts.Unrestricted {
				return errors.New("--only-project and --unrestricted don't go together")
			}
			var err error
			if opts.Projects, err = a.projectRefs(cmd, only); err != nil {
				return err
			}
			res, err := a.eng.RemoteProjects(cmd.Context(), name, opts)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(res)
			}
			switch res.Intent {
			case "published":
				fmt.Fprintf(a.stdout, "the interrupted push was on the remote already: recorded as generation %d\n", res.Gen)
			case "discarded":
				fmt.Fprintln(a.stdout, "discarded the interrupted push, publishing nothing")
			}
			for _, p := range res.AutoOff {
				fmt.Fprintf(a.stdout, "turned off automatic push and pull of %s\n", p)
			}
			if len(res.Projects) == 0 {
				fmt.Fprintf(a.stdout, "remote %s is unrestricted\n", name)
			} else {
				fmt.Fprintf(a.stdout, "remote %s is limited to %s\n", name, strings.Join(res.Projects, ", "))
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&only, "only-project", nil, "a project the remote is limited to (`REF`: an ID or a folder); repeatable")
	cmd.Flags().BoolVar(&opts.Unrestricted, "unrestricted", false, "remove the list: every project's history")
	cmd.Flags().BoolVar(&opts.DiscardIntent, "discard-intent", false, "settle an interrupted push first, dropping it unless already published")
	return cmd
}

func (a *app) remoteListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the remotes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			all, err := a.eng.Remotes()
			if err != nil {
				return err
			}
			if a.json {
				if all == nil {
					all = []engine.RemoteConfig{}
				}
				return a.printJSON(all)
			}
			for _, c := range all {
				line := fmt.Sprintf("%s\t%s\t%s", c.Name, c.Kind, c.Location())
				if len(c.Projects) > 0 {
					line += "\tprojects: " + strings.Join(c.Projects, ", ")
				}
				if c.Kind == engine.RemoteKindGCS {
					line += "\tcredentials: " + credentialsLabel(c.CredentialsFile)
					for _, l := range gcsSettingsLines(&c) {
						line += "\t" + l
					}
				}
				fmt.Fprintln(a.stdout, line)
			}
			return nil
		},
	}
}

// credentialsLabel is how a GCS remote's credentials are shown: the
// file's path, or ADC.
func credentialsLabel(path string) string {
	if path == "" {
		return "ADC"
	}
	return path
}

// credentialsPath returns the absolute path a --credentials or --file
// value names: a leading ~/ (or a bare ~) is the home folder, which no
// shell expands in --flag=~/…; a relative path is the current folder's.
// Symbolic links are kept as written.
func credentialsPath(p string) (string, error) {
	if p == "" {
		return "", errors.New("the credentials file's path is empty")
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expanding %s: %w", p, err)
		}
		p = filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return filepath.Abs(p)
}

func (a *app) remoteCredentialsCommand() *cobra.Command {
	var file string
	var adc bool
	cmd := &cobra.Command{
		Use:   "credentials NAME [--file FILE | --adc]",
		Short: "Show or change a GCS remote's credentials file",
		Long: `With no flag, print the credentials the GCS remote NAME uses: its own
credentials file, or ADC (Application Default Credentials).

--file FILE makes every use of the remote (push, pull, status, the
automatic worker) read FILE instead of Application Default Credentials;
--adc goes back to them. PairDB keeps only the path (~/ is expanded, a
relative path made absolute, symbolic links kept), never credentials.

The file is checked here, without reaching the remote: a regular file
no group or other may write, of type authorized_user (what gcloud auth
application-default login writes), service_account, or
impersonated_service_account over authorized_user source credentials,
naming only Google's endpoints. To make one for another Google account
without touching your default one:

  CLOUDSDK_CONFIG=~/.config/pairtree/gcloud gcloud auth application-default login
  pair-tree remote credentials NAME --file ~/.config/pairtree/gcloud/application_default_credentials.json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			set := cmd.Flags().Changed("file")
			if set && adc {
				return errors.New("give --file or --adc, not both")
			}
			var c *engine.RemoteConfig
			var err error
			switch {
			case set:
				path, perr := credentialsPath(file)
				if perr != nil {
					return perr
				}
				c, err = a.eng.RemoteSetCredentials(cmd.Context(), args[0], path)
			case adc:
				c, err = a.eng.RemoteSetCredentials(cmd.Context(), args[0], "")
			default:
				if c, err = a.eng.Remote(args[0]); err == nil && c.Kind != engine.RemoteKindGCS {
					err = fmt.Errorf("remote %s: %w", args[0], engine.ErrNotGCS)
				}
			}
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(map[string]string{"remote": c.Name, "credentials_file": c.CredentialsFile})
			}
			fmt.Fprintf(a.stdout, "remote %s: credentials: %s\n", c.Name, credentialsLabel(c.CredentialsFile))
			return nil
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "use this credentials `FILE`")
	cmd.Flags().BoolVar(&adc, "adc", false, "use Application Default Credentials")
	return cmd
}

// gcsSettingsFlags adds a GCS remote's endpoint and user project flags.
func gcsSettingsFlags(cmd *cobra.Command, endpoint *string, allow *bool, project *string) {
	cmd.Flags().StringVar(endpoint, "endpoint", "", "reach a GCS remote through this endpoint (`URL`: https://HOST[:PORT])")
	cmd.Flags().BoolVar(allow, "allow-token-to-endpoint", false, "allow sending the remote's OAuth tokens to an --endpoint that isn't one of Google's")
	cmd.Flags().StringVar(project, "user-project", "", "bill the remote's requests to this project (`ID`), as a requester-pays bucket needs")
}

// gcsSettingsLines describes a GCS remote's settings that aren't the
// defaults, one per line.
func gcsSettingsLines(c *engine.RemoteConfig) []string {
	var out []string
	if c.Endpoint != "" {
		l := "endpoint: " + c.Endpoint
		if c.TokenEndpointConsent != "" && c.TokenEndpointConsent == c.Endpoint {
			l += " (tokens allowed: not one of Google's endpoints)"
		}
		out = append(out, l)
	}
	if c.UserProject != "" {
		out = append(out, "user project: "+c.UserProject)
	}
	return out
}

func (a *app) remoteGCSCommand() *cobra.Command {
	var endpoint, userProject string
	var allowToken, discard bool
	cmd := &cobra.Command{
		Use:   "gcs NAME [--endpoint URL [--allow-token-to-endpoint]] [--user-project ID] [--discard-intent]",
		Short: "Show or change a GCS remote's endpoint and billing project",
		Long: `With no flag, print the endpoint the GCS remote NAME is reached through
and the project its requests are billed to.

--endpoint URL (an https origin, https://HOST[:PORT]) reaches the
remote through another endpoint; --endpoint "" goes back to
https://storage.googleapis.com. Google's endpoints are
storage.googleapis.com, www.googleapis.com, regional endpoints
(storage.LOCATION.rep.googleapis.com) and Private Service Connect
endpoints (storage-NAME.p.googleapis.com). Any other origin (an IP
address, another name, another port) receives the remote's OAuth
tokens, so it needs --allow-token-to-endpoint in the same command:
the consent is for that origin only.

--user-project ID bills the remote's requests to that project (the
principal needs serviceusage.services.use on it), as a requester-pays
bucket requires; --user-project "" stops.

A flag left out keeps its setting. The settings are checked locally;
the remote is contacted only in two cases, with authenticated requests.
Restoring settings an older version lost (both flags in one command)
first reads, through the restored settings, the format marker and the
generation this machine last read, if it read one, and refuses them
unless that generation is the same, digest for digest. And
--discard-intent, when the endpoint changes or lost settings are
restored while the remote has an interrupted push, settles that push
(below) through the old endpoint, or for a restore through the restored
settings: it reads the push's generation and records it as published if
it is there, finishing the push as pair-tree remote push would (which
can write that generation again, should it have gone meanwhile).
Otherwise --discard-intent does nothing. The remote stays the same
bucket and prefix, but an automatic push and pull mapping does nothing until pair-tree remote auto is run again. Changing
the endpoint is refused while the remote has an interrupted push
(settle it with pair-tree remote push or pull first, or pass
--discard-intent: through the old endpoint, it is recorded if its
generation is there, else dropped unpublished) or an interrupted pull.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var s engine.GCSSettings
			if cmd.Flags().Changed("endpoint") {
				s.Endpoint = &endpoint
			}
			if cmd.Flags().Changed("user-project") {
				s.UserProject = &userProject
			}
			s.AllowTokenToEndpoint, s.DiscardIntent = allowToken, discard
			res, err := a.eng.RemoteSetGCS(cmd.Context(), args[0], s)
			if err != nil {
				return err
			}
			c := res.Config
			if a.json {
				return a.printJSON(map[string]any{"remote": c.Name, "endpoint": c.Endpoint,
					"token_endpoint_consent": c.TokenEndpointConsent, "user_project": c.UserProject, "intent": res.Intent})
			}
			switch res.Intent {
			case "published":
				fmt.Fprintf(a.stdout, "remote %s: the interrupted push had published generation %d: recorded\n", c.Name, res.Gen)
			case "discarded":
				fmt.Fprintf(a.stdout, "remote %s: the interrupted push was discarded, unpublished\n", c.Name)
			}
			if c.SettingsLost() {
				fmt.Fprintf(a.stdout, "remote %s: its endpoint and user project were lost (an older version of Pairtree rewrote remote.json): restore both with --endpoint URL --user-project ID (\"\" for the default)\n", c.Name)
				return nil
			}
			lines := gcsSettingsLines(c)
			if c.Endpoint == "" {
				lines = append([]string{"endpoint: " + remote.GCSEndpoint + " (the default)"}, lines...)
			}
			if c.UserProject == "" {
				lines = append(lines, "user project: none")
			}
			for _, l := range lines {
				fmt.Fprintf(a.stdout, "remote %s: %s\n", c.Name, l)
			}
			return nil
		},
	}
	gcsSettingsFlags(cmd, &endpoint, &allowToken, &userProject)
	cmd.Flags().BoolVar(&discard, "discard-intent", false, "let an endpoint change settle the remote's interrupted push first, through the old endpoint")
	return cmd
}

func (a *app) remoteRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "remove NAME",
		Short: "Forget a remote on this machine",
		Long:  `Forget the remote named NAME here. The remote keeps everything it holds.`,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.eng.RemoteRemove(cmd.Context(), args[0]); err != nil {
				return err
			}
			if a.json {
				return a.printJSON(map[string]string{"removed": args[0]})
			}
			fmt.Fprintf(a.stdout, "removed remote %s\n", args[0])
			return nil
		},
	}
}

func optName(args []string) string {
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

func (a *app) remotePushCommand() *cobra.Command {
	var opts engine.PushOptions
	var projects []string
	cmd := &cobra.Command{
		Use:   "push [NAME] (--all | --project[=REF] | --thread T | --worktree W)... [--dry-run]",
		Short: "Publish local history to a remote",
		Long: `Publish history, with the file contents it names, to the remote NAME
(the only remote if there is one).

--all publishes every thread, worktree and project. Otherwise a selection
publishes what it names, closed over what that history refers to, so
threads it doesn't need stay on this machine:

  --project[=REF]  a project: its worktrees, its commit aliases and the
                   threads that own or owned its worktrees. REF is a
                   project ID or a folder in a clone of it; a bare
                   --project is the project of the current folder
                   (write --project=ID, with the equals sign)
  --thread T       a thread and the worktrees it owns or shares
  --worktree W     a worktree

They can be repeated and combined. What the selection refers to comes
along: owners, fork origins, merge sources, threads credited with its
edits, worktrees whose heads its events record. A worktree of another
project refuses the push, naming the references that reached it: add
that project to the selection to publish it. --dry-run lists every object
and what brought it in.

Push refuses while the remote has history this machine hasn't pulled
(run pair-tree remote pull first), and while a revert, delete or rename
in what it publishes is unfinished or a worktree has a pending owner
change. An interrupted push is finished by running it again.

Objects are uploaded --jobs at a time (16 by default); the new
generation, which makes them visible, is created only once all are on
the remote.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Jobs < 1 {
				return fmt.Errorf("--jobs must be at least 1")
			}
			if err := a.selection(cmd, "push", &opts.Select, projects, args, true); err != nil {
				return err
			}
			name, err := a.eng.RemoteName(optName(args))
			if err != nil {
				return err
			}
			res, err := a.eng.RemotePush(cmd.Context(), name, opts)
			if err != nil {
				return a.remoteError(err)
			}
			if a.json {
				return a.printJSON(res)
			}
			switch {
			case res.UpToDate:
				fmt.Fprintf(a.stdout, "%s is up to date (generation %d)\n", name, res.Gen)
			case res.DryRun:
				fmt.Fprintf(a.stdout, "would publish %s and %d %s to %s\n", countBatches(res.Logs), len(res.Docs), plural(len(res.Docs), "object's fields", "objects' fields"), name)
			default:
				fmt.Fprintf(a.stdout, "published %s and %d %s to %s as generation %d (%d %s uploaded, %d present)\n",
					countBatches(res.Logs), len(res.Docs), plural(len(res.Docs), "object's fields", "objects' fields"), name, res.Gen,
					res.Blobs, plural(res.Blobs, "blob", "blobs"), res.Present)
			}
			if res.DryRun {
				for _, in := range res.Included {
					fmt.Fprintf(a.stdout, "  %s: %s\n", in.Key, in.Why)
				}
			}
			a.printWithheld(res.Withheld)
			for _, k := range res.DeletedRemote {
				fmt.Fprintf(a.stdout, "left out, deleted on the remote: %s\n", k)
			}
			for _, k := range res.TombstonedRemote {
				fmt.Fprintf(a.stdout, "left out, tombstoned on the remote: %s\n", k)
			}
			for _, l := range res.LeftOut {
				fmt.Fprintf(a.stdout, "left out, needs history deleted on the remote: %s: needs %s\n", l.Key, l.Why)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&opts.Select.All, "all", false, "publish every thread, worktree and project")
	cmd.Flags().StringArrayVar(&projects, "project", nil, "publish a project's history (`REF`: an ID or a folder; bare: the current folder's)")
	cmd.Flags().Lookup("project").NoOptDefVal = "."
	cmd.Flags().StringArrayVar(&opts.Select.Threads, "thread", nil, "publish a thread and the worktrees it owns or shares")
	cmd.Flags().StringArrayVar(&opts.Select.Worktrees, "worktree", nil, "publish a worktree")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "report what would be published, uploading nothing")
	cmd.Flags().IntVar(&opts.Jobs, "jobs", engine.DefaultRemoteJobs, "how many objects to upload at once")
	return cmd
}

// selection checks and completes a push's or pull's selection: --all
// alone, or projects (resolved), threads and worktrees; with needAll,
// one of them must be given.
func (a *app) selection(cmd *cobra.Command, op string, sel *engine.PushSelection, projects, args []string, needAll bool) error {
	bare := slices.Contains(projects, ".")
	misplaced := func(arg string) bool {
		_, err := a.eng.Remote(arg)
		return strings.HasPrefix(arg, "proj_") && err != nil
	}
	if len(args) > 1 || len(args) == 1 && bare && misplaced(args[0]) {
		if bare {
			return fmt.Errorf("a project ID goes after an equals sign: --project=%s", args[len(args)-1])
		}
		return fmt.Errorf("%s takes at most one remote name, got %d arguments", op, len(args))
	}
	sel.Threads = slices.Compact(slices.Sorted(slices.Values(sel.Threads)))
	sel.Worktrees = slices.Compact(slices.Sorted(slices.Values(sel.Worktrees)))
	chosen := len(projects)+len(sel.Threads)+len(sel.Worktrees) > 0
	switch {
	case sel.All && chosen:
		return errors.New("--all is everything: give it alone, or a selection without it")
	case needAll && !sel.All && !chosen:
		return fmt.Errorf("%s needs --all, or a selection: --project, --thread or --worktree", op)
	}
	for _, ref := range projects {
		id, err := a.projectRef(cmd, ref)
		if err != nil {
			return err
		}
		if !slices.Contains(sel.Projects, id) {
			sel.Projects = append(sel.Projects, id)
		}
	}
	return nil
}

// projectRef resolves --project's value: a project ID, or a folder in a
// clone of the project.
func (a *app) projectRef(cmd *cobra.Command, ref string) (string, error) {
	id, err := a.rawProjectRef(cmd, ref)
	if err != nil {
		return "", err
	}
	// A project a join dropped stands for its survivor.
	to, redirected, err := a.eng.ResolveProject(id)
	if err != nil {
		return "", err
	}
	if redirected {
		a.diag("project %s was joined into %s: using %s", id, to, to)
	}
	return to, nil
}

// rawProjectRef resolves a project ID, taken as written, or a folder in
// a clone of the project.
func (a *app) rawProjectRef(cmd *cobra.Command, ref string) (string, error) {
	if strings.HasPrefix(ref, "proj_") && !strings.ContainsAny(ref, `/\`) {
		return ref, nil
	}
	dir, err := filepath.Abs(ref)
	if err != nil {
		return "", err
	}
	id, err := a.eng.ProjectOfFolder(cmd.Context(), dir)
	if err != nil {
		return "", fmt.Errorf("--project %s: %w", ref, err)
	}
	return id, nil
}

func countBatches(logs map[string]int) string {
	n := 0
	for _, c := range logs {
		n += c
	}
	return fmt.Sprintf("%d %s in %d %s", n, plural(n, "batch", "batches"), len(logs), plural(len(logs), "log", "logs"))
}

func (a *app) remotePullCommand() *cobra.Command {
	var opts engine.PullOptions
	var projects []string
	cmd := &cobra.Command{
		Use:   "pull [NAME] [--all | --project[=REF] | --thread T | --worktree W]... [--fork] [--ours SPEC]... [--theirs SPEC]... [--apply-deletes] [--dry-run]",
		Short: "Bring a remote's history into PairDB",
		Long: `Bring in everything the remote NAME (the only remote if there is one) has
that this machine hasn't pulled, as one transaction: new threads and
worktrees, new batches of the ones here, and their changed fields.

A selection brings in part of it, closed over what that history refers
to, and leaves the rest on the remote for a later pull:

  --project[=REF]  a project: its worktrees, its commit aliases and the
                   threads that own or owned its worktrees. REF is a
                   project ID (one here or on the remote) or a folder in
                   a clone of it; a bare --project is the project of the
                   current folder (write --project=ID, with the equals
                   sign)
  --thread T       a thread and the worktrees it owns or shares
  --worktree W     a worktree

They can be repeated and combined; --all, or none, pulls everything.
What the selection refers to comes along: owners and the threads that
changed a worktree's ownership, fork origins, merge sources, threads
credited with its edits, worktrees whose heads its events record. A
worktree of another project refuses the pull, naming the references
that reached it: add that project to the selection. --dry-run lists
every object and what brought it in.

Pull refuses, changing nothing, when a thread's or worktree's log here
and on the remote diverged, a field changed differently on both sides, or what it would
change is busy: a thread with an open turn or tool, a live session, an
unfinished revert, delete or rename, a checkout with an unfinished sync.
A thread or worktree deleted here isn't brought back unless something
pulled needs it. A project's commit aliases that diverged are combined:
the remote's records, then this machine's, so for a commit both sides
changed, this machine's last word stands (pull names those commits).

--fork splits what diverged: the remote's line keeps the IDs, and this
machine's line becomes forks (new threads and worktrees, forked where the
two lines part), which this machine's checkouts and sessions follow. Push
then publishes the forks; bring the lines together with
pair-tree worktree merge W --into W' (W' the fork of W).

--ours SPEC keeps this machine's value of a conflicting field, --theirs
SPEC takes the remote's; SPEC is ID.FIELD (as the refusal names it), ID
(all its conflicting fields) or all. A worktree's owner and a thread's
epoch go with the threads' events: --fork settles those.

Checkout files aren't touched: the next sync of each checkout writes the
pulled edits. A project new to this machine has no folder yet: adopt or
create a worktree in a clone of it, then mount the pulled worktrees.

--apply-deletes then removes this machine's copies of the threads and
worktrees the remote deleted, where each copy is exactly what was
deleted, nobody works in it (no checkout, live session, open tool or
unfinished operation), and nothing kept here needs it. A thread goes
with the worktrees it owns here, or stays with them; a worktree of it
that the remote keeps as a tombstone (remote delete --tombstone) stays
here as a tombstone too, when it is exactly what the remote froze. It lists what it
removed and what it kept, and why; with --dry-run it only lists them.
Only for a whole pull of a remote this machine doesn't restrict.

A remote that joined two projects (remote publish-join) has the pull
join them here first, as pair-tree project join does, when the pull
would write under either: the dropped project's worktrees and commit
aliases move to the survivor, and the pull then goes on. It refuses
where project join would (a remote limited to one of the two, automatic
push and pull set up for one only), saying what to change. --dry-run
shows that join and stops. An automatic pull does the same by itself
only where both projects have the same automatic mapping to this
remote, with pull on.

An interrupted manual pull, or apply, blocks every other command until a
pull from the same remote finishes it: a pull from another remote
refuses, naming the remote to pull. An interrupted automatic pull is
finished by the next command that takes PairDB's locks (a sync, a hook,
a push or pull), whichever remote it names; a command that only reads,
or a --dry-run, leaves it.

Objects are downloaded --jobs at a time (16 by default).`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Jobs < 1 {
				return fmt.Errorf("--jobs must be at least 1")
			}
			if err := a.selection(cmd, "pull", &opts.Select, projects, args, false); err != nil {
				return err
			}
			name, err := a.eng.RemoteName(optName(args))
			if err != nil {
				// With several remotes, say which one's interrupted
				// pull the advice to run remote pull meant.
				if p, perr := a.eng.PendingPull(); perr == nil && p != "" {
					return fmt.Errorf("%w (an interrupted pull from %s is waiting: pair-tree remote pull %s)", err, p, p)
				}
				return err
			}
			res, err := a.eng.RemotePull(cmd.Context(), name, opts)
			if err != nil {
				return a.remoteError(err)
			}
			if a.json {
				return a.printJSON(res)
			}
			if res.Recovered != "" {
				fmt.Fprintf(a.stdout, "finished an interrupted pull from %s\n", res.Recovered)
			}
			for _, j := range res.Joined {
				// The remote joined two projects: applied here first.
				fmt.Fprintf(a.stdout, "%s joined two projects; %s", name, joinText(j))
			}
			if res.JoinFirst {
				fmt.Fprintf(a.stdout, "the pull applies that join first: what it then brings in is previewed once the join is applied\n")
				return nil
			}
			for _, j := range res.JoinsLeft {
				fmt.Fprintf(a.stdout, "%s joined project %s into %s, which isn't applied here: a pull of either project applies it\n", name, j.Dropped, j.Into)
			}
			defer a.printApplied(res)
			if res.UpToDate {
				fmt.Fprintf(a.stdout, "%s has nothing new (generation %d)\n", name, res.Gen)
				a.printWithheld(res.Withheld)
				return nil
			}
			defer func() {
				if res.DryRun {
					for _, in := range res.Included {
						fmt.Fprintf(a.stdout, "  %s: %s\n", in.Key, in.Why)
					}
				}
				a.printWithheld(res.Withheld)
			}()
			verb := "pulled"
			if res.DryRun {
				verb = "would pull"
			}
			fmt.Fprintf(a.stdout, "%s %s to generation %d: %s, %d new %s, %d changed\n", verb, name, res.Gen,
				countBatches(res.Appended), len(res.Imported), plural(len(res.Imported), "object", "objects"), len(res.Docs))
			if len(res.Skipped) > 0 {
				fmt.Fprintf(a.stdout, "skipped, deleted here: %s\n", strings.Join(res.Skipped, ", "))
			}
			for _, f := range res.Forked {
				what := "forked"
				if res.DryRun {
					what = "would fork"
				}
				fmt.Fprintf(a.stdout, "%s %s at %d: this machine's line is now %s\n", what, f.Object, f.At, f.Fork)
			}
			for _, f := range res.Forked {
				if strings.HasPrefix(f.Object, "w/") && !res.DryRun {
					fmt.Fprintf(a.stdout, "  bring them together: pair-tree worktree merge %s --into %s\n", strings.TrimPrefix(f.Object, "w/"), f.Fork)
				}
			}
			if len(res.Rewritten) > 0 {
				fmt.Fprintf(a.stdout, "rewritten to name the forks: %s\n", strings.Join(res.Rewritten, ", "))
			}
			for _, m := range res.Moved {
				fmt.Fprintf(a.stdout, "checkout %s\n", m)
			}
			for _, s := range res.Settled {
				fmt.Fprintf(a.stdout, "settled %s\n", s)
			}
			for _, al := range res.Aliases {
				fmt.Fprintf(a.stdout, "commit %s: both sides changed its alias; this machine's %s stands\n", al.To, al.Kind)
			}
			a.printDuplicates(res.Duplicates)
			return nil
		},
	}
	cmd.Flags().BoolVar(&opts.Select.All, "all", false, "pull everything (as with no selection)")
	cmd.Flags().StringArrayVar(&projects, "project", nil, "pull a project's history (`REF`: an ID or a folder; bare: the current folder's)")
	cmd.Flags().Lookup("project").NoOptDefVal = "."
	cmd.Flags().StringArrayVar(&opts.Select.Threads, "thread", nil, "pull a thread and the worktrees it owns or shares")
	cmd.Flags().StringArrayVar(&opts.Select.Worktrees, "worktree", nil, "pull a worktree")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "plan the pull, changing nothing")
	cmd.Flags().BoolVar(&opts.Fork, "fork", false, "split diverged logs: this machine's line becomes forks")
	cmd.Flags().BoolVar(&opts.ApplyDeletes, "apply-deletes", false, "then remove the copies here of what the remote deleted, where each is exactly that")
	cmd.Flags().StringArrayVar(&opts.Ours, "ours", nil, "keep this machine's value of a conflicting field (ID.FIELD, ID or all)")
	cmd.Flags().StringArrayVar(&opts.Theirs, "theirs", nil, "take the remote's value of a conflicting field (ID.FIELD, ID or all)")
	cmd.Flags().IntVar(&opts.Jobs, "jobs", engine.DefaultRemoteJobs, "how many objects to download at once")
	return cmd
}

// printApplied prints what --apply-deletes removed (or would) and kept.
func (a *app) printApplied(res *engine.PullResult) {
	// tombstones says what becomes, or is, of the worktrees the remote
	// keeps as tombstones.
	unit := func(u engine.DeleteUnit, tombstones string) string {
		var keys []string
		if u.Thread != "" {
			keys = append(keys, "t/"+u.Thread)
		}
		for _, w := range u.Worktrees {
			keys = append(keys, "w/"+w)
		}
		out := strings.Join(keys, ", ")
		for i, w := range u.Tombstoned {
			if i == 0 {
				out += "; " + tombstones + ": "
			} else {
				out += ", "
			}
			out += "w/" + w
		}
		return out
	}
	// What the remote keeps as a tombstone stays here as one.
	verb, tombstones := "removed here, deleted on the remote", "kept as a tombstone, as on the remote"
	if res.DryRun {
		verb, tombstones = "would remove here, deleted on the remote", "would keep as a tombstone, as on the remote"
	}
	for _, u := range res.Applied {
		fmt.Fprintf(a.stdout, "%s: %s\n", verb, unit(u, tombstones))
	}
	for _, u := range res.Kept {
		// A kept unit's worktrees are as they were: live, and its
		// thread's.
		fmt.Fprintf(a.stdout, "kept here, deleted on the remote: %s\n", unit(u, "left as it is here, a tombstone on the remote"))
		for _, why := range u.Why {
			fmt.Fprintf(a.stdout, "  %s\n", why)
		}
	}
}

func (a *app) remoteStatusCommand() *cobra.Command {
	var verbose bool
	cmd := &cobra.Command{
		Use:   "status [NAME]",
		Short: "Compare PairDB with a remote",
		Long: `Compare every thread, worktree and project with the remote NAME (the
only remote if there is one): in sync, ahead (push), behind (pull),
local only (never pushed), diverged, deleted here, or deleted on the
remote (by pair-tree remote delete, a copy kept here). It reads the
remote and writes nothing.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := a.eng.RemoteName(optName(args))
			if err != nil {
				return err
			}
			res, err := a.eng.RemoteStatus(cmd.Context(), name)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(res)
			}
			if res.Read > res.Pulled {
				fmt.Fprintf(a.stdout, "remote %s: generation %d, pulled to %d, read to %d\n", name, res.Gen, res.Pulled, res.Read)
			} else {
				fmt.Fprintf(a.stdout, "remote %s: generation %d, pulled to %d\n", name, res.Gen, res.Pulled)
			}
			if res.Kind == engine.RemoteKindGCS {
				fmt.Fprintf(a.stdout, "credentials: %s\n", credentialsLabel(res.CredentialsFile))
				for _, l := range gcsSettingsLines(&engine.RemoteConfig{Endpoint: res.Endpoint, TokenEndpointConsent: res.TokenEndpointConsent, UserProject: res.UserProject}) {
					fmt.Fprintln(a.stdout, l)
				}
			}
			if res.Pending != "" {
				fmt.Fprintf(a.stdout, "an interrupted pull from %s: run pair-tree remote pull\n", res.Pending)
			}
			if len(res.Projects) > 0 {
				fmt.Fprintf(a.stdout, "limited to %s; %d %s left out\n", strings.Join(res.Projects, ", "), res.LeftOut, plural(res.LeftOut, "object", "objects"))
			}
			if res.Staged > 0 {
				fmt.Fprintf(a.stdout, "staged: %d %s (%s) an unfinished pull downloaded; the next pull uses them\n", res.Staged, plural(res.Staged, "object", "objects"), sizeString(res.StagedBytes))
			}
			counts := res.Counts()
			if len(counts) == 0 {
				fmt.Fprintf(a.stdout, "all %d %s in sync\n", len(res.Objects), plural(len(res.Objects), "object", "objects"))
			}
			for _, o := range res.Objects {
				if o.State == engine.RemoteInSync && o.LeftOut == "" && !verbose {
					continue
				}
				line := fmt.Sprintf("%-14s %s", o.State, o.Key)
				if len(o.Diverged) > 0 {
					line += " (logs: " + strings.Join(o.Diverged, ", ") + ")"
				}
				if len(o.Conflicts) > 0 {
					line += " (fields: " + strings.Join(o.Conflicts, ", ") + ")"
				}
				switch {
				case o.LeftOut != "" && strings.HasPrefix(o.Key, "p/"):
					line += " (its alias log is left out of pushes: needs " + o.LeftOut + ")"
				case o.LeftOut != "":
					line += " (left out of pushes: needs " + o.LeftOut + ")"
				}
				if o.MatchesDeleted {
					line += " (the copy here is what was deleted: remote pull --apply-deletes may remove it)"
				}
				if o.Frozen != nil {
					line += fmt.Sprintf(" (its history there is frozen at %d %s", *o.Frozen, plural(*o.Frozen, "batch", "batches"))
					if o.LocalMore {
						line += "; the copy here holds history past it, which stays here"
					}
					line += ")"
				}
				fmt.Fprintln(a.stdout, line)
			}
			a.printDuplicates(res.Duplicates)
			for _, j := range res.Joins {
				if j.Applied {
					fmt.Fprintf(a.stdout, "joined on the remote: project %s into %s (generation %d)\n", j.Dropped, j.Into, j.Gen)
				} else {
					fmt.Fprintf(a.stdout, "joined on the remote: project %s into %s (generation %d), not applied here: pair-tree remote pull %s applies it\n", j.Dropped, j.Into, j.Gen, name)
				}
			}
			for _, j := range res.Unpublished {
				fmt.Fprintf(a.stdout, "joined here, not on the remote: project %s into %s (pair-tree remote publish-join %s %s %s publishes it)\n", j.Dropped, j.Into, name, j.Dropped, j.Into)
			}
			if res.Maintenance != nil {
				var b strings.Builder
				writeMaintenance(&b, res.Maintenance)
				fmt.Fprint(a.stdout, b.String())
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "list the objects in sync too")
	return cmd
}

// remoteError prints a refusal's details, one per line, and returns it.
func (a *app) remoteError(err error) error {
	var ref *engine.RemoteRefusal
	if !errors.As(err, &ref) {
		return err
	}
	if a.json {
		if perr := a.printJSON(ref); perr != nil {
			return perr
		}
		return quietError{err}
	}
	a.diag("remote %s refused, changing nothing:", ref.Op)
	for _, g := range []struct {
		what  string
		items []string
	}{{"diverged", ref.Diverged}, {"conflicting field", ref.Conflicts}, {"busy", ref.Busy}, {"missing", ref.Missing}, {"damaged", ref.Damaged}, {"another project's worktree", ref.Crossing}, {"out of the remote's projects", ref.OutOfScope}, {"deleted on the remote", ref.DeletedRemote}, {"tombstoned on the remote", ref.Tombstoned}} {
		for _, it := range slices.Compact(slices.Sorted(slices.Values(g.items))) {
			a.diag("  %s: %s", g.what, it)
		}
	}
	for _, j := range ref.Joins {
		a.diag("  the remote joined project %s, which isn't applied here: a pull of either project applies it", j)
	}
	if len(ref.Crossing) > 0 {
		verb := "publish"
		if ref.Op == "pull" {
			verb = "bring it in"
		}
		a.diag("add that project (--project=ID) or worktree (--worktree W) to the selection to %s", verb)
	}
	if len(ref.OutOfScope) > 0 {
		a.diag("the remote is limited to its projects (pair-tree remote projects NAME): leave these out of the selection, or change the list")
	}
	if len(ref.Tombstoned) > 0 {
		a.diag("the copy here of a worktree the remote tombstoned doesn't hold the history needed, and a pull never changes a live copy: pair-tree thread delete its owner here (a worktree no thread owns: pair-tree thread create --worktree W, then delete that thread), which leaves its checkouts' folders; then pull again")
	}
	if ref.Op == "pull" && len(ref.Diverged) > 0 {
		a.diag("pair-tree remote pull --fork keeps both lines: this machine's becomes forks")
	}
	if ref.Op == "pull" && len(ref.Conflicts) > 0 {
		a.diag("settle fields with --ours SPEC or --theirs SPEC (an owner or epoch with --fork)")
	}
	return quietError{err}
}

// printDuplicates lists the remote's projects that are a local
// project's repository under another ID.
func (a *app) printDuplicates(ds []engine.ProjectDuplicate) {
	for _, d := range ds {
		if d.Joined {
			fmt.Fprintf(a.stdout, "project %s was joined into %s here and is here again: run pair-tree project join %s %s\n", d.Remote, d.Local, d.Remote, d.Local)
			continue
		}
		fmt.Fprintf(a.stdout, "project %s is %s, as local project %s is: choose one with --project (adopt, worktree create), or join them (pair-tree project join %[1]s %[3]s)\n", d.Remote, d.Canonical, d.Local)
	}
}

// printWithheld lists the threads a restricted remote's credits left as
// IDs.
func (a *app) printWithheld(ws []engine.PushInclusion) {
	for _, w := range ws {
		fmt.Fprintf(a.stdout, "withheld, kept as an ID: %s (%s)\n", w.Key, w.Why)
	}
}

func (a *app) remoteDeleteCommand() *cobra.Command {
	var opts engine.RemoteDeleteOptions
	cmd := &cobra.Command{
		Use:   "delete [NAME] (--thread T | --worktree W)... [--tombstone] [--dry-run]",
		Short: "Delete threads and worktrees from a remote, not from this machine",
		Long: `Delete threads, with the worktrees the remote says they own, and
worktrees from the remote NAME (the only remote if there is one), so a
later pair-tree remote gc can remove their history from it.

Nothing changes in this PairDB, and other machines keep their copies:
afterwards no machine pushes those objects there again (a push leaves
them out, and refuses one that names them or needs them), pull ignores
them, and remote status shows a copy as "deleted on the remote". To
delete a copy too, use pair-tree thread delete.

Delete refuses, naming each reference, while anything the remote keeps
would need what it deletes: a fork of it, a merge from it, a worktree
its threads owned or restored, a thread whose events name its
worktrees. Add those to what it deletes, or leave the object.

--tombstone deletes a thread whose worktrees kept history still needs
(a fork's origin, a merge's source): the thread's conversation goes,
and each such worktree stays on the remote as a tombstone, whole,
ownerless and frozen, so what refers to it still replays. A kept fork
keeps its parent's ID, and its own copies of the parent's messages up
to its fork point (they are listed: delete those threads too to remove
them). A tombstone goes with a later remote delete once nothing the
remote keeps needs it. Once a remote holds a tombstone, versions of
Pairtree without them refuse the remote. The delete also records which
projects each thread it leaves a fork of belonged to, so a machine
that restricts the remote to some projects can still tell where the
fork belongs; versions of Pairtree without that record refuse the
remote from such a delete on. See docs/DESIGN.md, "Remote tombstones"
and "Placing a deleted parent".

--dry-run lists what would go and whether this machine holds history of
it the remote doesn't, writing nothing. Delete reads every project's
history, so it refuses on a remote this machine restricts to some
projects. See docs/DESIGN.md, "Deleting on a remote".`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Jobs < 1 {
				return fmt.Errorf("--jobs must be at least 1")
			}
			if len(opts.Threads)+len(opts.Worktrees) == 0 {
				return fmt.Errorf("name what to delete: --thread T or --worktree W")
			}
			name, err := a.eng.RemoteName(optName(args))
			if err != nil {
				return err
			}
			res, err := a.eng.RemoteDelete(cmd.Context(), name, opts)
			var ref *engine.RemoteDeleteRefusal
			if errors.As(err, &ref) {
				if a.json {
					if perr := a.printJSON(ref); perr != nil {
						return perr
					}
					return quietError{err}
				}
				a.diag("remote delete refused, changing nothing: what the remote keeps needs what it would delete")
				for _, n := range ref.Needed {
					a.diag("  %s", n)
				}
				a.diag("add those to what it deletes, or leave them")
				if ref.Tombstone && !opts.Tombstone {
					a.diag("or pass --tombstone: the worktrees kept history needs stay as tombstones, and a kept fork keeps its parent's ID")
				}
				return quietError{err}
			}
			if err != nil {
				return a.remoteError(err)
			}
			if a.json {
				return a.printJSON(res)
			}
			if res.PushPending {
				fmt.Fprintf(a.stdout, "an interrupted push is waiting: remote delete (not --dry-run) settles it first\n")
			}
			verb := "deleted"
			if res.DryRun {
				verb = "would delete"
			}
			for _, o := range res.Objs {
				here := ""
				switch o.Here {
				case "same":
					here = "; kept here"
				case "more":
					here = "; kept here, with history the remote doesn't have"
				case "other":
					here = "; kept here, with another history"
				}
				if o.WasTombstone {
					here += "; a tombstone nothing the remote keeps needs any more"
				}
				fmt.Fprintf(a.stdout, "%s %s (%s%s)\n", verb, o.Key, countBatches(o.Batches), here)
				if len(o.Placed) > 0 {
					fmt.Fprintf(a.stdout, "  recorded for its forks: it belonged to %s\n", strings.Join(o.Placed, ", "))
				}
			}
			tverb := "tombstoned"
			if res.DryRun {
				tverb = "would tombstone"
			}
			for _, o := range res.Tombstoned {
				fmt.Fprintf(a.stdout, "%s %s (%s kept, frozen, without an owner: what the remote keeps needs its history)\n", tverb, o.Key, countBatches(o.Batches))
			}
			for _, d := range res.Descendants {
				fmt.Fprintf(a.stdout, "kept: %s descends from %s (through %s) and may hold copies of its messages up to its fork point; delete it too to remove them\n", d.Key, d.Chain[len(d.Chain)-1], strings.Join(d.Chain, " ← "))
			}
			if !res.DryRun {
				fmt.Fprintf(a.stdout, "generation %d of %s deletes them; pair-tree remote gc removes their history\n", res.Gen, name)
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&opts.Threads, "thread", nil, "delete a thread and the worktrees it owns on the remote")
	cmd.Flags().StringArrayVar(&opts.Worktrees, "worktree", nil, "delete a worktree")
	cmd.Flags().BoolVar(&opts.Tombstone, "tombstone", false, "keep, as frozen tombstones, the worktrees that kept history needs")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "report what would be deleted, writing nothing")
	cmd.Flags().IntVar(&opts.Jobs, "jobs", engine.DefaultRemoteJobs, "how many objects to download at once")
	return cmd
}

func (a *app) remoteGCCommand() *cobra.Command {
	var opts engine.RemoteGCOptions
	cmd := &cobra.Command{
		Use:   "gc [NAME] [--grace DUR] [--dry-run] [--jobs N]",
		Short: "Remove from a remote what no generation can name any more",
		Long: `Remove from the remote NAME (the only remote if there is one) the
objects no generation can name any more: the history of threads and
worktrees pair-tree remote delete removed, and what a push uploaded but
never published.

gc holds no lock on the remote, and other machines push and pull
meanwhile: it first retires the locations it will remove, with a new
generation, so nothing reads or writes them again, then removes them.
A location stays --grace after the generation that retired it (24h by
default), so a pull that read the remote before then finds what it was
downloading; one that finds it gone reads the remote again.

--dry-run lists what would be retired, removed and kept, writing
nothing on the remote. gc reads every project's history, so it refuses
on a remote this machine restricts to some projects. On Google Cloud
Storage it needs permission to delete objects, which push and pull
don't: a second remote name for the same bucket with
--credentials can carry it. See docs/DESIGN.md, "Remote garbage
collection".`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Jobs < 1 {
				return fmt.Errorf("--jobs must be at least 1")
			}
			if opts.Grace < 0 {
				return fmt.Errorf("--grace can't be negative")
			}
			name, err := a.eng.RemoteName(optName(args))
			if err != nil {
				return err
			}
			res, err := a.eng.RemoteGC(cmd.Context(), name, opts)
			if err != nil {
				return a.remoteError(err)
			}
			if a.json {
				return a.printJSON(res)
			}
			if res.PushPending {
				fmt.Fprintf(a.stdout, "an interrupted push is waiting: remote gc (not --dry-run) settles it first\n")
			}
			retire, remove := "retired", "removed"
			if res.DryRun {
				retire, remove = "would retire", "would remove"
			}
			fmt.Fprintf(a.stdout, "%s at generation %d: %d reachable %s\n", name, res.Read, res.Reachable, plural(res.Reachable, "object", "objects"))
			if len(res.Retired) > 0 {
				fmt.Fprintf(a.stdout, "%s %s (%s)", retire, objectKinds(res.Retired), plural(len(res.Retired), "location", "locations"))
				if res.Gen > 0 {
					fmt.Fprintf(a.stdout, " in generation %d", res.Gen)
				}
				fmt.Fprintln(a.stdout)
			}
			fmt.Fprintf(a.stdout, "%s %s\n", remove, objectKinds(res.Deleted))
			if len(res.Kept) > 0 {
				until := res.Kept[0].Until
				for _, k := range res.Kept {
					if k.Until.After(until) {
						until = k.Until
					}
				}
				var keys []string
				for _, k := range res.Kept {
					keys = append(keys, k.Key)
				}
				fmt.Fprintf(a.stdout, "kept for the grace: %s (all can go by %s)\n", objectKinds(keys), until.Local().Format(time.RFC3339))
			}
			for _, k := range res.Unknown {
				fmt.Fprintf(a.stdout, "left alone: %s\n", k)
			}
			return nil
		},
	}
	cmd.Flags().DurationVar(&opts.Grace, "grace", engine.DefaultRemoteGCGrace, "keep a retired location this long after the generation that retired it")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "report what would be retired and removed, writing nothing on the remote")
	cmd.Flags().IntVar(&opts.Jobs, "jobs", engine.DefaultRemoteJobs, "how many objects to download or remove at once")
	return cmd
}

func (a *app) remoteTrimCommand() *cobra.Command {
	var opts engine.RemoteTrimOptions
	cmd := &cobra.Command{
		Use:   "trim-tombstones [NAME] [--dry-run] [--jobs N]",
		Short: "Cut each tombstone's log on a remote to what kept history refers to",
		Long: `Cut the log of each worktree the remote NAME (the only remote if there
is one) keeps as a tombstone, after the last batch that anything the
remote keeps refers into: a fork's origin, an edit's or merge's source,
a merge base, a thread event's head. A tombstone nothing refers into by
position keeps its start and no log. Sequence numbers, and every state
at or before the cut, mean what they did. remote gc then reclaims what
was cut.

The first trim of a remote makes it unreadable to older versions of
pair-tree, which stop at the generation it writes: upgrade every
machine that uses the remote first. A machine whose copy of a trimmed
worktree is longer keeps it as it is; what it recorded past the cut can
no longer be referred to on this remote.

--dry-run lists what would be cut, writing nothing on the remote. It
reads every project's history, so it refuses on a remote this machine
restricts to some projects. See docs/DESIGN.md, "Trimming tombstones".`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Jobs < 1 {
				return fmt.Errorf("--jobs must be at least 1")
			}
			name, err := a.eng.RemoteName(optName(args))
			if err != nil {
				return err
			}
			res, err := a.eng.RemoteTrim(cmd.Context(), name, opts)
			if err != nil {
				return a.remoteError(err)
			}
			if a.json {
				return a.printJSON(res)
			}
			if res.PushPending {
				fmt.Fprintf(a.stdout, "an interrupted push is waiting: remote trim-tombstones (not --dry-run) settles it first\n")
			}
			fmt.Fprintf(a.stdout, "%s at generation %d: %d %s\n", name, res.Read, res.Tombstones, plural(res.Tombstones, "tombstone", "tombstones"))
			if len(res.Trimmed) == 0 {
				fmt.Fprintln(a.stdout, "nothing to trim")
				return nil
			}
			cut := "cut"
			if res.DryRun {
				cut = "would cut"
			}
			for _, t := range res.Trimmed {
				why := "nothing kept refers into it"
				if t.Seq > 0 {
					why = fmt.Sprintf("%s needs sequence %d", t.By, t.Seq)
				}
				fmt.Fprintf(a.stdout, "%s %s from %d to %d %s: %s\n", cut, t.Key, t.Was, t.Batches, plural(t.Batches, "batch", "batches"), why)
			}
			if res.Gen > 0 {
				fmt.Fprintf(a.stdout, "wrote generation %d; remote gc reclaims what was cut\n", res.Gen)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "report what would be cut, writing nothing on the remote")
	cmd.Flags().IntVar(&opts.Jobs, "jobs", engine.DefaultRemoteJobs, "how many objects to download at once")
	return cmd
}

func (a *app) remoteCompactCommand() *cobra.Command {
	var opts engine.RemoteCompactOptions
	cmd := &cobra.Command{
		Use:   "compact [NAME] [--grace DUR] [--dry-run] [--jobs N]",
		Short: "Write a checkpoint of a remote's state and remove the generations behind it",
		Long: `Write a checkpoint of the state of the remote NAME (the only remote if
there is one), and remove the generations it replaces, so the remote's
chain of generations stops growing and a machine reading it for the
first time reads one object instead of every generation.

compact holds no lock on the remote, and other machines push, pull,
delete and collect meanwhile. The first compaction of a remote makes it
unreadable to older versions of pair-tree, which stop at the
generation it writes (the fence): upgrade every machine that uses the
remote first. The generations up to the fence are kept for good.

It also forgets the retirements remote gc recorded for the keys of
deleted threads and worktrees, once they are older than --grace (24h
by default). A compaction of format 6 forgets those of the alias
batches of projects joined into others too: a remote is of format 6
from its first trim-tombstones on, or from a compaction run with
--format 6, and versions of pair-tree without it then refuse the
remote, so upgrade every machine first.

--dry-run lists what would be written and removed, writing nothing on
the remote. On Google Cloud Storage compact needs permission to delete
objects, as remote gc does. See docs/DESIGN.md, "Compacting the
generations".`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Jobs < 1 {
				return fmt.Errorf("--jobs must be at least 1")
			}
			if opts.Grace < 0 {
				return fmt.Errorf("--grace can't be negative")
			}
			name, err := a.eng.RemoteName(optName(args))
			if err != nil {
				return err
			}
			res, err := a.eng.RemoteCompact(cmd.Context(), name, opts)
			if err != nil {
				return a.remoteError(err)
			}
			if a.json {
				return a.printJSON(res)
			}
			if res.PushPending {
				fmt.Fprintf(a.stdout, "an interrupted push is waiting: remote compact (not --dry-run) settles it first\n")
			}
			fmt.Fprintf(a.stdout, "%s at generation %d\n", name, res.Read)
			wrote, removed := "wrote", "removed"
			if res.DryRun {
				wrote, removed = "would write", "would remove"
			}
			switch {
			case res.Gen > 0:
				fmt.Fprintf(a.stdout, "%s checkpoint %d (a new compaction generation)\n", wrote, res.Checkpoint)
			case res.Written:
				fmt.Fprintf(a.stdout, "%s checkpoint %d (finishing an interrupted compaction)\n", wrote, res.Checkpoint)
			case res.Checkpoint > 0:
				fmt.Fprintf(a.stdout, "checkpoint %d is the newest: nothing new to compact\n", res.Checkpoint)
			default:
				fmt.Fprintf(a.stdout, "nothing to compact\n")
			}
			if res.Gen > 0 && res.Fence == res.Gen {
				fmt.Fprintf(a.stdout, "generation %d is the remote's fence: older versions of pair-tree no longer read it\n", res.Fence)
			}
			if res.Forgot > 0 {
				fmt.Fprintf(a.stdout, "forgot the retirements of %d %s of deleted objects and joined projects\n", res.Forgot, plural(res.Forgot, "key", "keys"))
			}
			if len(res.Deleted) > 0 {
				gens := 0
				for _, k := range res.Deleted {
					if strings.HasPrefix(k, "gen/") {
						gens++
					}
				}
				fmt.Fprintf(a.stdout, "%s %d %s and %d %s\n", removed, gens, plural(gens, "generation", "generations"),
					len(res.Deleted)-gens, plural(len(res.Deleted)-gens, "checkpoint", "checkpoints"))
			}
			for _, k := range res.Unknown {
				fmt.Fprintf(a.stdout, "left alone: %s\n", k)
			}
			return nil
		},
	}
	cmd.Flags().DurationVar(&opts.Grace, "grace", engine.DefaultRemoteGCGrace, "forget the retirements of deleted objects' keys older than this")
	cmd.Flags().IntVar(&opts.Format, "format", 0, "write the compaction in this format if the remote isn't there yet: 6, which also forgets the retirements of joined projects' alias batches, and which older versions of pair-tree refuse")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "report what would be written and removed, writing nothing on the remote")
	cmd.Flags().IntVar(&opts.Jobs, "jobs", engine.DefaultRemoteJobs, "how many objects to remove at once")
	return cmd
}

func (a *app) remotePublishJoinCommand() *cobra.Command {
	var opts engine.RemotePublishJoinOptions
	cmd := &cobra.Command{
		Use:   "publish-join NAME DROPPED SURVIVOR [DROPPED SURVIVOR]… [--dry-run] [--jobs N]",
		Short: "Publish project joins made here to a remote",
		Long: `Publish to the remote NAME the join of project DROPPED into project
SURVIVOR that pair-tree project join made on this machine (project IDs,
as pair-tree project list shows them). The remote then says the two are
one project: every machine's pull joins them the same way, a machine
pulling for the first time gets one project, and the dropped project's
document and commit aliases leave the remote (remote gc removes the
alias objects).

Until it is published, a join reaches a remote only as the worktrees'
project and the survivor's commit aliases, and other machines join for
themselves. Nothing else publishes a join: not a push, not automatic
push and pull. Naming the two projects and the remote is the say-so.

Push the survivor first (pair-tree remote push NAME --project=SURVIVOR),
and pull first if the remote has commit aliases of the survivor that
aren't here: publish-join says which. Commit aliases other machines
published under the dropped project since are put under the
survivor's. The remote's worktrees of the dropped project move to the
survivor, the ones this machine never pulled included.

The first join published to a remote makes it unreadable to older
versions of pair-tree: upgrade every machine that uses the remote
first.

Several joins are published in the order given, one after the other,
each named by its two projects. All are checked against the joins made
here before any is published. A join the remote refuses stops the run:
what was published stays, and the rest is listed as not tried (a
publication can leave the next one needing a pull first). When the
remote already joins A into B and this machine has since joined B into
C, publish B C: that puts A under C too.

--dry-run shows what would be published, writing nothing (each join
as the remote is now, not as the joins before it would leave it). See
docs/DESIGN.md, "Publishing a join".`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) < 3 || len(args)%2 != 1 {
				return errors.New("give the remote, then each join as its two project IDs: NAME DROPPED SURVIVOR [DROPPED SURVIVOR]…")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Jobs < 1 {
				return fmt.Errorf("--jobs must be at least 1")
			}
			name, err := a.eng.RemoteName(args[0])
			if err != nil {
				return err
			}
			for _, id := range args[1:] {
				if !strings.HasPrefix(id, "proj_") || strings.ContainsAny(id, `/\`) {
					return fmt.Errorf("%q isn't a project ID (pair-tree project list shows them)", id)
				}
			}
			var pairs []engine.JoinPair
			for i := 1; i < len(args); i += 2 {
				pairs = append(pairs, engine.JoinPair{Dropped: args[i], Survivor: args[i+1]})
			}
			all, err := a.eng.RemotePublishJoins(cmd.Context(), name, pairs, opts)
			if all == nil {
				return a.remoteError(err)
			}
			// What was done is said whatever stopped the rest; as JSON,
			// one pair alone is printed as it always was.
			switch {
			case a.json && len(pairs) == 1 && err != nil:
			case a.json && len(pairs) == 1:
				if perr := a.printJSON(all.Published[0]); perr != nil {
					return perr
				}
			case a.json:
				if perr := a.printJSON(all); perr != nil {
					return perr
				}
			default:
				for _, res := range all.Published {
					a.printPublishedJoin(name, res)
				}
				if n := len(all.Published); n > 0 && !opts.DryRun && !allAlready(all.Published) {
					fmt.Fprintf(a.stdout, "older versions of pair-tree no longer read %s\n", name)
				}
			}
			if err != nil {
				st := all.Stopped
				switch {
				case st == nil:
					// An earlier interrupted push or publication, not a
					// pair of this run.
					a.diag("no join was tried after that: an earlier push or publication to %s was interrupted and couldn't be finished (pair-tree remote status %s; the same command again, or pair-tree remote pull %s, tries once more)", name, name, name)
				case st.State == engine.JoinPublished:
					a.diag("the join of %s into %s is on %s (generation %d), but recording that here stopped: run the command again, or pair-tree remote pull %s, to finish", st.Dropped, st.Survivor, name, st.Gen, name)
				case st.State == engine.JoinMaybePublished:
					a.diag("the join of %s into %s may or may not be on %s (generation %d): run the command again, or pair-tree remote pull %s, to find out and finish", st.Dropped, st.Survivor, name, st.Gen, name)
				case len(pairs) > 1:
					a.diag("the join of %s into %s was not published:", st.Dropped, st.Survivor)
				}
				for _, p := range all.Left {
					a.diag("not tried: the join of %s into %s", p.Dropped, p.Survivor)
				}
				return a.remoteError(err)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "show what would be published, writing nothing")
	cmd.Flags().IntVar(&opts.Jobs, "jobs", engine.DefaultRemoteJobs, "how many objects to transfer at once")
	return cmd
}

func allAlready(rs []*engine.RemoteJoinPublished) bool {
	for _, r := range rs {
		if !r.Already {
			return false
		}
	}
	return true
}

// printPublishedJoin prints what one publication did, or would do.
func (a *app) printPublishedJoin(name string, res *engine.RemoteJoinPublished) {
	if res.Already {
		fmt.Fprintf(a.stdout, "%s already joins %s into %s (read to generation %d)\n", name, res.Dropped, res.Survivor, res.Read)
		return
	}
	verb, moves, puts := "published", "moved", "put"
	if res.DryRun {
		verb, moves, puts = "would publish", "would move", "would put"
	}
	if res.DryRun {
		fmt.Fprintf(a.stdout, "%s the join of %s into %s to %s (at generation %d)\n", verb, res.Dropped, res.Survivor, name, res.Read)
	} else {
		fmt.Fprintf(a.stdout, "%s the join of %s into %s to %s: generation %d\n", verb, res.Dropped, res.Survivor, name, res.Gen)
	}
	fmt.Fprintf(a.stdout, "%s %d %s of the remote's to %s\n", moves, res.Worktrees, plural(res.Worktrees, "worktree", "worktrees"), res.Survivor)
	if res.AliasBatches+res.AliasSkipped > 0 {
		fmt.Fprintf(a.stdout, "commit alias batches: %s %d under %s, %d already there\n", puts, res.AliasBatches, res.Survivor, res.AliasSkipped)
	}
}

// objectKinds counts remote objects by kind: "3 blobs, 1 start, 2
// batches".
func objectKinds(keys []string) string {
	var blobs, starts, batches int
	for _, k := range keys {
		if _, key, ok := engine.ParseRehome(k); ok {
			k = key
		}
		switch {
		case strings.HasPrefix(k, "blobs/"):
			blobs++
		case strings.HasSuffix(k, "/start"):
			starts++
		default:
			batches++
		}
	}
	return fmt.Sprintf("%d %s, %d %s, %d %s", blobs, plural(blobs, "blob", "blobs"), starts, plural(starts, "start", "starts"), batches, plural(batches, "batch", "batches"))
}
