package main

import (
	"fmt"
	"slices"
	"strings"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/lock"
)

// flagSpec describes one flag for the help texts, the guide pages, the
// man pages, the validation and the shell completions.
type flagSpec struct {
	name   string // long name, written --name
	short  string // optional one-letter alias, written -s
	arg    string // placeholder of the value ("PATH", or the values "ssd|hdd"), "" for a switch
	desc   string // short, lower case, no final period
	values string // completion of the value: "file", "dir", "dataset" or a word list
}

// spell returns how the flag is written in help texts: "-v, --verbose".
func (f flagSpec) spell() string {
	s := "--" + f.name
	if f.short != "" {
		s = "-" + f.short + ", " + s
	}
	if f.arg != "" {
		s += " " + f.arg
	}
	return s
}

// globalFlags apply to every command, before or after it.
var globalFlags = []flagSpec{
	{name: "config", arg: "PATH", desc: "config file (default: " + defaultConfigText() + ")", values: "file"},
	{name: "state-dir", arg: "DIR", desc: "state directory (default: " + defaultStateDirText() + ")", values: "dir"},
	{name: "log-format", arg: "FORMAT", desc: "auto, pretty, text or json (default: auto)", values: "auto pretty text json"},
	{name: "debug", desc: "log debug messages too"},
	{name: "lock", arg: "PATH", desc: "mover lock file (default: " + lock.DefaultPath + ")", values: "file"},
	{name: "allow-unsafe-paths", desc: "warn instead of refusing an unsafe config or state dir"},
	{name: "version", desc: "show the version of zfs-tierd and OpenZFS"},
}

// Command flags; each command lists the ones it accepts. The same flag
// has the same words in every command.
var (
	flagVerbose = flagSpec{name: "verbose", short: "v", desc: "list every file or path"}
	flagNow     = flagSpec{name: "now", desc: "start even outside the schedule"}
	flagAll     = flagSpec{name: "all", desc: "close windows on all pools, not only the config's"}
	flagFull    = flagSpec{name: "full", desc: "also scan every file (slow, like the nightly scan)"}
	flagTo      = flagSpec{name: "to", arg: "ssd|hdd", desc: "where to move the files (required)", values: "ssd hdd"}
	flagDataset = flagSpec{name: "dataset", arg: "DATASET", desc: "move a whole filesystem instead of paths", values: "dataset"}
	flagYes     = flagSpec{name: "yes", desc: "do not ask"}
	flagDryRun  = flagSpec{name: "dry-run", desc: "show what would move, change nothing in ZFS"}
	flagMinAge  = flagSpec{name: "min-age", arg: "DURATION",
		desc: "min_age of every dataset, this run only (e.g. 2h, 7d, 0)", values: "0 1h 2h 24h 7d"}
	flagEmergency = flagSpec{name: "emergency", desc: "emergency run: oldest files of pools above stop_at"}
	flagJSON      = flagSpec{name: "json", desc: "print one JSON document for scripts"}
	flagGuide     = flagSpec{name: "guide", desc: "show the guide pages of all commands or of COMMAND"}
	flagDays      = flagSpec{name: "days", arg: "N", desc: "list the runs and count the emergency runs of the last N days", values: "1 7 30"}
	flagShort     = flagSpec{name: "short", desc: "one line per pool"}
	flagUntil     = flagSpec{name: "until", arg: "DURATION|DATE", desc: "keep on the SSD this long or until DATE, not min_age", values: "7d 30d 90d"}
	// flagRecoverInterval is an advanced knob (tests use short intervals).
	flagRecoverInterval = flagSpec{name: "recover-interval", arg: "DURATION",
		desc: "how often to close crashed windows (default: 5m)", values: "1m 5m 15m"}
)

// command is one command or subcommand. The table below is the single
// source for the help texts, the generated parts of the guide pages
// (guide/COMMAND.md, also the source of the man pages), the flag
// validation and the shell completions. The help is the short form of
// the guide page: the long story belongs there.
type command struct {
	name  string
	args  string // positional arguments in the usage line: "PATH ..."
	short string // one line for the command list
	// group is the heading the command is listed under in the general
	// help; top-level commands only.
	group string
	// usage replaces the generated usage line ("NAME [FLAGS] ARGS"),
	// one entry per line, each without "zfs-tierd ".
	usage []string
	long  string // 1–3 imperative sentences for --help
	// examples are command lines, optionally with a "   # note"; every
	// one is in the guide page too.
	examples []string
	flags    []flagSpec
	// nargs: -1 any number of arguments, otherwise exactly nargs;
	// minArgs: at least that many.
	nargs, minArgs int
	// values completes the arguments: "file", "dataset", "setkey" (the
	// keys of config get and set, and datasets) or a word list.
	values string
	// subs are the subcommands ("dataset add"); a command with subs runs
	// without one too and then takes no arguments. They share the guide
	// and man page of their parent.
	subs []command
	// parent is set for subcommands (init).
	parent *command
}

func init() {
	for i := range commands {
		for j := range commands[i].subs {
			commands[i].subs[j].parent = &commands[i]
		}
	}
	// In the table it would refer to itself.
	findCommand("help").values = names()
}

// fullName is "dataset add" for a subcommand, else the name.
func (c *command) fullName() string {
	if c.parent != nil {
		return c.parent.name + " " + c.name
	}
	return c.name
}

// root is the command whose guide and man page c belongs to.
func (c *command) root() *command {
	if c.parent != nil {
		return c.parent
	}
	return c
}

// sub returns the subcommand name of c, nil if there is none.
func (c *command) sub(name string) *command {
	for i := range c.subs {
		if c.subs[i].name == name {
			return &c.subs[i]
		}
	}
	return nil
}

// subNames is "add remove".
func (c *command) subNames() string {
	var n []string
	for _, s := range c.subs {
		n = append(n, s.name)
	}
	return strings.Join(n, " ")
}

// withSubs returns c followed by its subcommands.
func (c *command) withSubs() []*command {
	cs := []*command{c}
	for i := range c.subs {
		cs = append(cs, &c.subs[i])
	}
	return cs
}

var shells = []string{"bash", "zsh", "fish"}

// The groups of the general help; each top-level command is in one.
const (
	groupSetUp = "Set up"
	groupDaily = "Day to day"
	groupOther = "Other"
)

// groups is the order of the groups in the general help.
var groups = []string{groupSetUp, groupDaily, groupOther}

var commands = []command{
	{
		name:  "dataset",
		group: groupSetUp,
		short: "show, add or remove the datasets to tier",
		long: `Show the configured datasets with their rules, the pool findings and
the datasets that can be added. Change nothing; the subcommands change
the config. Give a DATASET by name or by its mountpoint.`,
		examples: []string{
			"zfs-tierd dataset",
			"zfs-tierd dataset add tank/data",
		},
		flags: []flagSpec{flagJSON},
		subs: []command{
			{
				name: "add", args: "DATASET ...", nargs: -1, minArgs: 1, values: "dataset",
				short: "add datasets, create the config if missing",
				long: `Add datasets to the config; create it from the template if missing.
Refuse datasets that are not ready and write nothing. If a dataset only
lacks special_small_blocks, show the zfs set commands and ask first;
without a terminal, pass --yes.`,
				flags: []flagSpec{flagYes},
				examples: []string{
					"zfs-tierd dataset add tank/data",
					"zfs-tierd dataset add --yes tank/vm   # also set special_small_blocks",
					"zfs-tierd dataset add /tank/media     # by its mountpoint",
				},
			},
			{
				name: "remove", args: "DATASET ...", nargs: -1, minArgs: 1, values: "dataset",
				short: "remove datasets from the config",
				long: `Remove datasets and the comment lines above them from the config.
Change nothing in ZFS: print the command that undoes special_small_blocks.`,
				examples: []string{
					"zfs-tierd dataset remove tank/old",
				},
			},
		},
	},
	{
		name:  "config",
		group: groupSetUp,
		short: "show the global options, edit the config, get or set options",
		long: `Show the config's path, the global options with their defaults and the
hooks. Change nothing; edit and set change it. Show and change the
datasets with zfs-tierd dataset.`,
		examples: []string{
			"zfs-tierd config",
			"zfs-tierd config set schedule 01:00-05:00",
		},
		flags: []flagSpec{flagJSON},
		subs: []command{
			{
				name:  "edit",
				short: "edit the config in an editor, check it, then save",
				long: `Open a copy of the config in $SUDO_EDITOR, $VISUAL or $EDITOR (else
editor, nano, vi). Save it only if it is valid; if not, edit again or
quit. Create the config from the template if missing. Change nothing in
ZFS; needs a terminal.`,
				examples: []string{
					"zfs-tierd config edit",
					"EDITOR=vim zfs-tierd config edit",
				},
			},
			{
				name: "get", args: "[DATASET] KEY", nargs: -1, minArgs: 1, values: "setkey",
				short: "print the value of one option",
				long: `Print the value of one option in effect, defaults included, alone on
a line for scripts; with DATASET, an option of that dataset. Print a
list one item per line, nothing for an option without a value. Change
nothing. The keys are those of zfs-tierd config set --help.`,
				examples: []string{
					"zfs-tierd config get schedule",
					"zfs-tierd config get tank/data rules.min_age",
				},
			},
			{
				name: "set", args: "[DATASET] KEY VALUE ...", nargs: -1, minArgs: 2, values: "setkey",
				short: "change one option in the config",
				long: `Set one option of the config; with DATASET, an option of that dataset.
Change only its line and keep the comments; write nothing if the result
is invalid. Give rules.pinned one VALUE per pattern, none to empty it.
Change nothing in ZFS.

` + keyList("Global keys:", config.KeyNames(false)) + "\n" + keyList("Dataset keys:", config.KeyNames(true)),
				examples: []string{
					"zfs-tierd config set schedule 01:00-05:00",
					"zfs-tierd config set tank/data rules.min_age 7d",
					`zfs-tierd config set tank/data rules.pinned "*.iso" cache/`,
				},
			},
		},
	},
	{
		name:  "check",
		group: groupSetUp,
		short: "check pools and datasets, print the fixes",
		long: `Check the pools and datasets of the config and print the command that
fixes each problem. Change nothing. Exit 0 when tiering can run, 1 on
errors.`,
		examples: []string{
			"zfs-tierd check",
			"zfs-tierd check --full   # also find files the mover can never move",
		},
		flags: []flagSpec{flagFull, flagJSON},
	},
	{
		name:  "status",
		group: groupDaily,
		short: "show SSD and HDD fill, data per dataset, runs, problems, daemon",
		long: `Show per pool the SSD and HDD fill and when the SSD fills up, per
dataset its data on the SSD and the HDDs, the last run and its
problems, the emergency runs, the daemon and the schedule. Change
nothing.`,
		examples: []string{
			"zfs-tierd status",
			"zfs-tierd status --days 7   # also list the runs of a week",
			"zfs-tierd status --short    # for MOTD, tmux or a status bar",
		},
		flags: []flagSpec{flagDays, flagVerbose, flagShort, flagJSON},
	},
	{
		name: "explain", args: "PATH ...", nargs: -1, minArgs: 1, values: "file",
		group: groupDaily,
		short: "say why files are on the SSD or the HDDs",
		long: `Say where the data of a file is, whether the next run moves it, and if
not, the rule that keeps it and when it will move. For a directory, sum
up its files by reason. Take no lock and change nothing.`,
		examples: []string{
			"zfs-tierd explain /tank/data/db/main.sqlite",
			"zfs-tierd explain -v /tank/data/photos   # every file with its reason",
		},
		flags: []flagSpec{flagVerbose, flagJSON},
	},
	{
		name:  "run-once",
		group: groupDaily,
		short: "run the nightly mover now (all datasets, by the rules)",
		long: `Move files from the SSD to the HDDs now, until the schedule ends.
Outside the schedule do nothing without --now. Close crashed windows first.
With --dry-run, show what a run would move: take no lock, change nothing
in ZFS.`,
		examples: []string{
			"zfs-tierd run-once --now",
			"zfs-tierd run-once --now --min-age 2h   # make room on the SSD now",
			"zfs-tierd run-once --dry-run -v         # list what would move",
		},
		flags: []flagSpec{flagNow, flagMinAge, flagEmergency, flagDryRun, flagVerbose, flagJSON},
	},
	{
		name: "move", args: "PATH ...", nargs: -1, values: "file",
		group: groupDaily,
		short: "move paths or a dataset now, ignoring the schedule and min_age",
		usage: []string{
			"move --to ssd|hdd [FLAGS] PATH ...",
			"move --to ssd|hdd [FLAGS] --dataset DATASET",
		},
		long: `Move files and directories of a configured tree to the HDDs or the SSD
now. Show an overview first and ask; without a terminal, pass --yes.`,
		examples: []string{
			"zfs-tierd move --to hdd /tank/data/old-photos",
			"zfs-tierd move --to ssd --until 30d /tank/data/project",
			"zfs-tierd move --to hdd --dataset tank/data/archive",
		},
		flags: []flagSpec{flagTo, flagDataset, flagUntil, flagYes, flagDryRun, flagVerbose},
	},
	{
		name: "pin", args: "PATH ...", nargs: -1, minArgs: 1, values: "file",
		group: groupDaily,
		short: "move paths to the SSD now and keep them there for good",
		long: `Move files and directories of a configured tree to the SSD now and pin
them: the nightly runs leave them there until zfs-tierd unpin. A
mountpoint pins its whole filesystem. Show an overview first and ask;
without a terminal, pass --yes.`,
		examples: []string{
			"zfs-tierd pin /tank/data/project",
			"zfs-tierd pin --yes /tank/data/db /tank/vm/images",
			"zfs-tierd pin --dry-run -v /tank/data/project",
		},
		flags: []flagSpec{flagYes, flagDryRun, flagVerbose},
	},
	{
		name: "unpin", args: "PATH ...", nargs: -1, minArgs: 1, values: "file",
		group: groupDaily,
		short: "end the pin of paths, the nightly runs move them by the rules",
		long: `Remove the pins of files and directories, and the keep entries of
move --to ssd for them. Move nothing now: the nightly runs move the
files to the HDDs by the rules. To move them now, run
zfs-tierd move --to hdd PATH.`,
		examples: []string{
			"zfs-tierd unpin /tank/data/project",
		},
	},
	{
		name:  "pins",
		group: groupDaily,
		short: "list pinned and kept paths and where their files are",
		long: `List the pins of zfs-tierd pin and the paths kept by move --to ssd,
each with where its files were at the last run, and the rules.pinned
patterns of each dataset. Read the keep list and look at the paths, not
at the blocks: take no lock and change nothing.`,
		examples: []string{
			"zfs-tierd pins",
			"zfs-tierd pins --json",
		},
		flags: []flagSpec{flagJSON},
	},
	{
		name:  "daemon",
		group: groupOther,
		short: "run the mover every night (systemd service)",
		long: `Run the mover once a night in the schedule and an emergency run when the
SSD fills up; close windows left open by a crash. Started by zfs-tierd.service.
Read the config again on SIGHUP (systemctl reload zfs-tierd); config edit,
config set and dataset add/remove send it. SIGTERM stops the mover and
closes its window.`,
		examples: []string{
			"systemctl enable --now zfs-tierd",
		},
		flags: []flagSpec{flagRecoverInterval},
	},
	{
		name:  "recover",
		group: groupOther,
		short: "close windows left open by a crash",
		long: `Close windows left open by a crash: restore special_small_blocks from
the journal. Do nothing while a zfs-tierd run is in progress. run-once,
move and the daemon do this by themselves.`,
		examples: []string{
			"zfs-tierd recover",
			"zfs-tierd recover --all",
		},
		flags: []flagSpec{flagAll},
	},
	{
		name: "completion", args: strings.Join(shells, "|"), nargs: 1, values: strings.Join(shells, " "),
		group: groupOther,
		short: "print a shell completion script",
		long:  `Print the completion script for bash, zsh or fish. Runs without root.`,
		examples: []string{
			"zfs-tierd completion bash > /etc/bash_completion.d/zfs-tierd",
			`zfs-tierd completion zsh > "${fpath[1]}/_zfs-tierd"`,
			"zfs-tierd completion fish > ~/.config/fish/completions/zfs-tierd.fish",
		},
	},
	{
		name: "help", args: "[COMMAND]", nargs: -1,
		group: groupOther,
		short: "show this help, a command's help or the guide pages",
		long: `Show the commands and the global flags, like zfs-tierd --help; with
COMMAND, its help, like zfs-tierd COMMAND --help. With --guide, show the
guide pages of all commands in one piece, or only COMMAND's, in a pager
on a terminal. Runs without root.`,
		examples: []string{
			"zfs-tierd help dataset add",
			"zfs-tierd help --guide",
			"zfs-tierd help --guide move > move.txt   # plain text, no pager",
		},
		flags: []flagSpec{flagGuide},
	},
}

func findCommand(name string) *command {
	for i := range commands {
		if commands[i].name == name {
			return &commands[i]
		}
	}
	return nil
}

// allows reports whether the flag (long or short name) is valid for c.
func (c *command) allows(name string) bool {
	if name == "help" || name == "h" || slices.ContainsFunc(globalFlags, func(f flagSpec) bool { return f.name == name }) {
		return true
	}
	return slices.ContainsFunc(c.flags, func(f flagSpec) bool { return f.name == name || f.short == name })
}

// writeFlags prints an aligned flag list.
func writeFlags(b *strings.Builder, flags []flagSpec) {
	w := 0
	for _, f := range flags {
		w = max(w, len(f.spell()))
	}
	for _, f := range flags {
		fmt.Fprintf(b, "  %-*s  %s\n", w, f.spell(), f.desc)
	}
}

// generalUsage is the usage line of the general help.
const generalUsage = "zfs-tierd [FLAGS] COMMAND"

// generalHint follows the usage line of the general help.
const generalHint = `Start with "zfs-tierd dataset". More: zfs-tierd COMMAND --help, help --guide`

// usageText is the general help: commands and global flags.
func usageText() string {
	var b strings.Builder
	b.WriteString("Usage: " + generalUsage + "\n" + generalHint + "\n\n")
	w := 0
	for _, c := range commands {
		w = max(w, len(c.name))
	}
	for i, g := range groups {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(g + ":\n")
		for _, c := range commands {
			if c.group == g {
				fmt.Fprintf(&b, "  %-*s  %s\n", w, c.name, c.short)
			}
		}
	}
	b.WriteString("\nFlags (before or after the command):\n")
	writeFlags(&b, globalFlags)
	return b.String()
}

// usageLines returns the usage lines of c, each starting "zfs-tierd ",
// followed by those of its subcommands.
func (c *command) usageLines() []string {
	var ls []string
	if len(c.usage) > 0 {
		for _, u := range c.usage {
			ls = append(ls, "zfs-tierd "+u)
		}
	} else {
		s := "zfs-tierd " + c.fullName()
		if len(c.flags) > 0 {
			s += " [FLAGS]"
		}
		if c.args != "" {
			s += " " + c.args
		}
		ls = append(ls, s)
	}
	for i := range c.subs {
		ls = append(ls, c.subs[i].usageLines()...)
	}
	return ls
}

// usageBlock is "Usage: …" with further usage lines aligned below.
func (c *command) usageBlock() string {
	var b strings.Builder
	for i, u := range c.usageLines() {
		if i == 0 {
			b.WriteString("Usage: " + u + "\n")
		} else {
			b.WriteString("       " + u + "\n")
		}
	}
	return b.String()
}

// helpText is the help of one command: the short form of its guide page.
func (c *command) helpText() string {
	var b strings.Builder
	b.WriteString(c.usageBlock())
	b.WriteString("\n" + c.long + "\n")
	if len(c.subs) > 0 {
		b.WriteString("\nSubcommands:\n")
		w := 0
		for _, s := range c.subs {
			w = max(w, len(s.name))
		}
		for _, s := range c.subs {
			fmt.Fprintf(&b, "  %-*s  %s\n", w, s.name, s.short)
		}
	}
	if len(c.flags) > 0 {
		b.WriteString("\nFlags:\n")
		writeFlags(&b, c.flags)
	}
	b.WriteString("\nExamples:\n")
	for _, e := range c.examples {
		b.WriteString("  " + e + "\n")
	}
	b.WriteString("\nGlobal flags: zfs-tierd --help. More: zfs-tierd help --guide\n")
	return b.String()
}
