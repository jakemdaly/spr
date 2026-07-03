package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/ejoffe/rake"
	"github.com/ejoffe/spr/config"
	"github.com/ejoffe/spr/config/config_parser"
	"github.com/ejoffe/spr/git"
	"github.com/ejoffe/spr/git/realgit"
	"github.com/ejoffe/spr/github/githubclient"
	"github.com/ejoffe/spr/spr"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/urfave/cli/v2"
)

var (
	version = "dev"
	commit  = "dversion"
	date    = "unknown"
)

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func init() {
	zerolog.SetGlobalLevel(zerolog.InfoLevel)
	log.Logger = log.With().Caller().Logger().Output(zerolog.ConsoleWriter{Out: os.Stderr})
}

// handleEditSequence is an internal command used as a git sequence editor.
// It rewrites 'pick <hash>' to 'edit <hash>' for a target commit in the rebase todo file.
// Usage: spr _edit-sequence <commit-hash-prefix> <todo-file>
func handleEditSequence() {
	if len(os.Args) < 4 || os.Args[1] != "_edit-sequence" {
		return
	}
	hashPrefix := os.Args[2]
	todoFile := os.Args[3]

	data, err := os.ReadFile(todoFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading todo file: %s\n", err)
		os.Exit(1)
	}

	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	var lines []string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "pick "+hashPrefix) {
			line = strings.Replace(line, "pick ", "edit ", 1)
		}
		lines = append(lines, line)
	}

	err = os.WriteFile(todoFile, []byte(strings.Join(lines, "\n")+"\n"), 0644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error writing todo file: %s\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// configField pairs a repo config key (its yaml name) with a pointer to the
// underlying struct field, so config values can be read and written generically.
type configField struct {
	key string
	ptr interface{}
}

// repoConfigFields returns the settable repo config keys in declaration order.
func repoConfigFields(cfg *config.Config) []configField {
	var fields []configField
	rake.IterConfig(cfg.Repo, func(ptr interface{}, path rake.Path, tags map[string]string) {
		yamlTag, ok := tags["yaml"]
		if !ok {
			return
		}
		key := strings.Split(yamlTag, ",")[0] // strip ",omitempty" etc.
		if key == "" || key == "-" {
			return
		}
		fields = append(fields, configField{key: key, ptr: ptr})
	})
	return fields
}

func formatConfigValue(ptr interface{}) string {
	switch v := ptr.(type) {
	case *string:
		return *v
	case *int:
		return strconv.Itoa(*v)
	case *bool:
		return strconv.FormatBool(*v)
	case *[]string:
		return strings.Join(*v, ",")
	default:
		return fmt.Sprintf("%v", ptr)
	}
}

// handleConfig implements `git spr config [<key> [<value>]]`, reading and
// writing the repository .spr.yml. It runs before GitHub client creation so it
// never requires a token or network access.
//
// Usage:
//
//	git spr config                 list all repo config keys and values
//	git spr config <key>           print the value of one key
//	git spr config <key> <value>   set a key and write .spr.yml
func handleConfig(cfg *config.Config, gitcmd git.GitInterface, args []string) {
	fields := repoConfigFields(cfg)

	// No key: list everything.
	if len(args) == 0 {
		for _, f := range fields {
			fmt.Printf("%s=%s\n", f.key, formatConfigValue(f.ptr))
		}
		os.Exit(0)
	}

	key := args[0]
	var target *configField
	for i := range fields {
		if fields[i].key == key {
			target = &fields[i]
			break
		}
	}
	if target == nil {
		fmt.Fprintf(os.Stderr, "unknown config key: %s\nrun 'git spr config' to list valid keys\n", key)
		os.Exit(1)
	}

	// One arg: print the value.
	if len(args) == 1 {
		fmt.Println(formatConfigValue(target.ptr))
		os.Exit(0)
	}

	// Two+ args: set the value.
	value := args[1]

	// Validation for keys with constraints.
	if key == "githubBranch" && strings.Contains(value, "/") {
		fmt.Fprintf(os.Stderr, "invalid githubBranch %q: branch name must not contain '/'\n", value)
		os.Exit(1)
	}

	switch p := target.ptr.(type) {
	case *string:
		*p = value
	case *int:
		n, err := strconv.Atoi(value)
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid integer value for %s: %q\n", key, value)
			os.Exit(1)
		}
		*p = n
	case *bool:
		b, err := strconv.ParseBool(value)
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid boolean value for %s: %q (use true/false)\n", key, value)
			os.Exit(1)
		}
		*p = b
	default:
		fmt.Fprintf(os.Stderr, "config key %s is not settable from the CLI; edit .spr.yml directly\n", key)
		os.Exit(1)
	}

	rake.LoadSources(cfg.Repo, rake.YamlFileWriter(config_parser.RepoConfigFilePath(gitcmd)))
	fmt.Printf("%s=%s\n", key, formatConfigValue(target.ptr))
	os.Exit(0)
}

func main() {
	// If git launched us as the no-op editor, exit immediately.
	realgit.HandleNoopEditor()

	// Handle internal _edit-sequence command before any git/config initialization.
	// This is invoked by git as a sequence editor during 'spr edit'.
	handleEditSequence()

	gitcmd := realgit.NewGitCmd(config.DefaultConfig())
	//  check that we are inside a git dir
	var output string
	err := gitcmd.Git("status --porcelain", &output)
	if err != nil {
		fmt.Println(output)
		fmt.Println(err)
		os.Exit(2)
	}

	cfg := config_parser.ParseConfig(gitcmd)

	// Handle `git spr config` before GitHub client creation so it works with no
	// token and no network, and even when the stored base branch is currently
	// invalid (so it can be used to fix it).
	if len(os.Args) >= 2 && os.Args[1] == "config" {
		handleConfig(cfg, gitcmd, os.Args[2:])
		return
	}

	err = config_parser.CheckConfig(cfg)
	if err != nil {
		fmt.Println(err)
		os.Exit(2)
	}
	gitcmd = realgit.NewGitCmd(cfg)

	ctx := context.Background()
	client := githubclient.NewGitHubClient(ctx, cfg)
	stackedpr := spr.NewStackedPR(cfg, client, gitcmd)

	detailFlag := &cli.BoolFlag{
		Name:  "detail",
		Value: false,
		Usage: "Show detailed status bits output",
	}

	textFlag := &cli.BoolFlag{
		Name:    "text",
		Aliases: []string{"t"},
		Value:   false,
		Usage:   "Show plain text output (URL : title)",
	}

	cli.AppHelpTemplate = `NAME:
   {{.Name}} - {{.Usage}}

USAGE:
   {{.HelpName}} {{if .VisibleFlags}}[global options]{{end}}{{if .Commands}} command [command options]{{end}} {{if .ArgsUsage}}{{.ArgsUsage}}{{else}}[arguments...]{{end}}

GLOBAL OPTIONS:
{{range .VisibleFlags}}{{"\t"}}{{.}}
{{end}}
COMMANDS:
{{range .Commands}}{{if not .HideHelp}}   {{join .Names ","}}{{ "\t"}}{{.Usage}}{{ "\n" }}{{end}}{{end}}
AUTHOR: {{range .Authors}}{{ . }}{{end}}
VERSION: fork of {{.Version}}
`

	app := &cli.App{
		Name:                 "spr",
		Usage:                "Stacked Pull Requests on GitHub",
		HideVersion:          true,
		Version:              fmt.Sprintf("%s : %s : %s\n", version, date, truncate(commit, 8)),
		EnableBashCompletion: true,
		Authors: []*cli.Author{
			{
				Name:  "Eitan Joffe",
				Email: "eitan@inigolabs.com",
			},
		},
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "detail",
				Value: false,
				Usage: "Show detailed status bits output",
			},
			&cli.BoolFlag{
				Name:  "profile",
				Value: false,
				Usage: "Show runtime profiling info",
			},
			&cli.BoolFlag{
				Name:  "verbose",
				Value: false,
				Usage: "Show verbose logging",
			},
			&cli.BoolFlag{
				Name:  "debug",
				Value: false,
				Usage: "Show runtime debug info",
			},
		},
		Before: func(c *cli.Context) error {
			if c.IsSet("debug") {
				zerolog.SetGlobalLevel(zerolog.DebugLevel)
				rake.LoadSources(&cfg, rake.DebugWriter(os.Stdout))
			}
			if c.IsSet("profile") {
				stackedpr.ProfilingEnable()
			}
			if c.IsSet("detail") || cfg.User.StatusBitsHeader {
				stackedpr.DetailEnabled = true
			}
			if c.IsSet("verbose") {
				cfg.User.LogGitCommands = true
				cfg.User.LogGitHubCalls = true
			}
			client.MaybeStar(ctx, cfg)
			return nil
		},
		Commands: []*cli.Command{
			{
				Name:    "status",
				Aliases: []string{"s", "st"},
				Usage:   "Show status of open pull requests",
			Action: func(c *cli.Context) error {
				if c.IsSet("text") {
					stackedpr.TextEnabled = true
				}
				stackedpr.StatusPullRequests(ctx)
				return nil
			},
				Flags: []cli.Flag{
					detailFlag,
					textFlag,
				},
			},
			{
				Name:  "sync",
				Usage: "Synchronize local stack with remote",
				Action: func(c *cli.Context) error {
					stackedpr.SyncStack(ctx)
					return nil
				},
			},
			{
				Name:    "update",
				Aliases: []string{"u", "up"},
				Usage:   "Update and create pull requests for updated commits in the stack",
			Before: func(c *cli.Context) error {
				// only override whatever was set in yaml if flag is explicitly present
				if c.IsSet("no-rebase") {
					cfg.User.NoRebase = c.Bool("no-rebase")
				}
				if c.IsSet("fetch") && c.IsSet("no-fetch") {
					return fmt.Errorf("cannot use both --fetch and --no-fetch")
				}
				if c.IsSet("fetch") {
					cfg.User.NoFetch = !c.Bool("fetch")
				}
				if c.IsSet("no-fetch") {
					cfg.User.NoFetch = c.Bool("no-fetch")
				}
				return nil
			},
				Action: func(c *cli.Context) error {
					if c.IsSet("count") {
						count := c.Uint("count")
						stackedpr.UpdatePullRequests(ctx, c.StringSlice("reviewer"), &count)
					} else {
						stackedpr.UpdatePullRequests(ctx, c.StringSlice("reviewer"), nil)
					}
					return nil
				},
				Flags: []cli.Flag{
					detailFlag,
					&cli.StringSliceFlag{
						Name:    "reviewer",
						Aliases: []string{"r"},
						Usage:   "Add the specified reviewer to newly created pull requests",
					},
					&cli.UintFlag{
						Name:    "count",
						Aliases: []string{"c"},
						Usage:   "Update a specified number of pull requests from the bottom of the stack",
					},
				&cli.BoolFlag{
					Name:    "no-rebase",
					Aliases: []string{"nr"},
					Usage:   "Disable rebasing",
					// this env var is needed as previous versions used the env var itself to pass intent to logic
					// layer ops so it is likely relied on as a feature by users at this point
					EnvVars: []string{"SPR_NOREBASE"},
				},
			&cli.BoolFlag{
				Name:    "fetch",
				Aliases: []string{"f"},
				Usage:   "Enable fetch (overrides noFetch config)",
				EnvVars: []string{"SPR_FETCH"},
			},
			&cli.BoolFlag{
				Name:    "no-fetch",
				Aliases: []string{"nf"},
				Usage:   "Disable fetch",
				EnvVars: []string{"SPR_NOFETCH"},
			},
				},
			},
			{
				Name:  "merge",
				Usage: "Merge all mergeable pull requests",
				Action: func(c *cli.Context) error {
					if c.IsSet("count") {
						count := c.Uint("count")
						stackedpr.MergePullRequests(ctx, &count)
					} else {
						stackedpr.MergePullRequests(ctx, nil)
					}
					return nil
				},
				Flags: []cli.Flag{
					detailFlag,
					&cli.UintFlag{
						Name:    "count",
						Aliases: []string{"c"},
						Usage:   "Merge a specified number of pull requests from the bottom of the stack",
					},
				},
			},
		{
			Name:    "amend",
			Aliases: []string{"a"},
			Usage:   "Amend a commit in the stack",
			Flags: []cli.Flag{
				&cli.BoolFlag{
					Name:    "update",
					Aliases: []string{"u"},
					Usage:   "Run spr update after amend",
				},
			},
			Action: func(c *cli.Context) error {
				stackedpr.AmendCommit(ctx)
				if c.Bool("update") {
					stackedpr.UpdatePullRequests(ctx, nil, nil)
				}
				return nil
			},
		},
		{
			Name:    "edit",
			Aliases: []string{"e"},
			Usage:   "Edit a commit in the stack",
			Flags: []cli.Flag{
				&cli.BoolFlag{
					Name:    "done",
					Aliases: []string{"d"},
					Usage:   "Finish editing and restore the stack",
				},
				&cli.BoolFlag{
					Name:    "update",
					Aliases: []string{"u"},
					Usage:   "Run spr update after finishing edit (use with --done)",
				},
				&cli.BoolFlag{
					Name:  "abort",
					Usage: "Abort the current edit session",
				},
			},
			Action: func(c *cli.Context) error {
				if c.Bool("abort") {
					stackedpr.EditCommitAbort(ctx)
				} else if c.Bool("done") {
					stackedpr.EditCommitDone(ctx, c.Bool("update"))
				} else {
					stackedpr.EditCommit(ctx)
				}
				return nil
			},
		},
		{
			Name:  "check",
			Usage: "Run pre merge checks (configured by MergeCheck in repository config)",
			Action: func(c *cli.Context) error {
				stackedpr.RunMergeCheck(ctx)
				return nil
			},
		},
			{
				Name:      "config",
				Usage:     "Get or set repository config values in .spr.yml",
				ArgsUsage: "[<key> [<value>]]",
				Action: func(c *cli.Context) error {
					// Handled early in main() before client creation; this
					// registration exists for help/discoverability.
					handleConfig(cfg, gitcmd, c.Args().Slice())
					return nil
				},
			},
			{
				Name:  "version",
				Usage: "Show version info",
				Action: func(c *cli.Context) error {
					return cli.Exit(c.App.Version, 0)
				},
			},
		},
		After: func(c *cli.Context) error {
			if c.IsSet("profile") {
				stackedpr.ProfilingSummary()
			}
			return nil
		},
	}

	app.Run(os.Args)
}
