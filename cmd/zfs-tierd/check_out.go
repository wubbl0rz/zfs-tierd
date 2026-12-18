package main

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// printCheck renders a check report for humans: the ZFS version, one
// table row per pool and dataset, every warning, error and note with
// its fix, and a one-line summary.
func printCheck(out *ui.Out, r *check.Report) {
	if r.Userland != "" {
		head := "OpenZFS " + r.Userland
		if r.Kmod != r.Userland {
			head = fmt.Sprintf("OpenZFS %s (kernel module %s)", r.Userland, r.Kmod)
		}
		if r.RewriteP != nil {
			var fl []string
			if *r.RewriteP {
				fl = append(fl, "-P")
			}
			if r.RewriteC != nil && *r.RewriteC {
				fl = append(fl, "-C")
			}
			if len(fl) > 0 {
				head += ", zfs rewrite " + strings.Join(fl, " ")
			} else {
				head += ", zfs rewrite without -P"
			}
		}
		out.Println(head)
		out.Println("")
	}

	if len(r.Rows) > 0 {
		rows := make([][]string, len(r.Rows))
		for i, row := range r.Rows {
			rows[i] = []string{row.Name, row.Type, row.Special, row.Fill, row.SSB, count(row.Filesystems), row.Status}
		}
		out.NewTable(
			ui.Col{Name: "NAME"}, ui.Col{Name: "TYPE"}, ui.Col{Name: "SPECIAL"},
			ui.Col{Name: "SSD FILL"}, ui.Col{Name: "SMALL BLOCKS"}, ui.Col{Name: "FILESYSTEMS", Right: true}, ui.Col{Name: "STATUS"},
		).Rows(rows)
		out.Println("")
	}

	shown := false
	for _, f := range r.Findings {
		if f.Level < slog.LevelWarn && !f.Note {
			continue
		}
		scope := f.Scope
		if scope == "" {
			scope = "warning"
			if f.Level >= slog.LevelError {
				scope = "error"
			}
		}
		out.Printf("%s: %s\n", ui.Escape(scope), ui.Escape(f.Text()))
		for _, fix := range f.Fix {
			out.Printf("  %s\n", ui.Escape(fix))
		}
		shown = true
	}
	if shown {
		out.Println("")
	}

	var sum []string
	if n := r.Errors(); n > 0 {
		sum = append(sum, out.Red(ui.Plural(n, "error")))
	}
	if n := r.Warnings(); n > 0 {
		sum = append(sum, out.Yellow(ui.Plural(n, "warning")))
	}
	if len(sum) == 0 {
		sum = []string{"everything ok"}
	}
	out.Println(strings.Join(sum, ", "))
	if !r.FilesScanned && len(r.Rows) > 0 {
		out.Println(out.Dim(check.NotScannedMsg))
		out.Println(out.Dim("  " + check.NotScannedFix))
	}
}

// printRecovered renders the windows recover closed and how many it left
// open (us); "no open windows" only if there were none.
func printRecovered(out *ui.Out, ws []zfs.Recovered, us []zfs.Unclosed, incomplete bool) {
	defer func() {
		// Each one was logged above with its fix.
		ours, unreadable, other := 0, 0, 0
		for _, u := range us {
			switch {
			case u.Ours:
				ours++
			case u.Error():
				unreadable++
			default:
				other++
			}
		}
		if ours > 0 {
			out.Println(fmt.Sprintf("left %s outside the configured trees", ui.Plural(ours, "open window")))
			out.Println("  " + zfs.AllFix)
		}
		if unreadable > 0 {
			out.Println(fmt.Sprintf("left %s with an unreadable journal: see the fixes above",
				ui.Plural(unreadable, "open window")))
		}
		if other > 0 {
			out.Println(fmt.Sprintf("ignored %s", ui.Plural(other, "window journal")))
		}
	}()
	if len(ws) == 0 {
		switch {
		case len(us) > 0:
		case incomplete:
			// Some pools could not be looked into (warnings above).
			out.Println("no open windows on the readable pools")
		default:
			out.Println("no open windows")
		}
		return
	}
	rows := make([][]string, len(ws))
	for i, w := range ws {
		rows[i] = []string{w.Dataset, zfs.PropSpecialSmallBlocks, ui.Prop(w.Journal.Value), string(w.Journal.Source)}
		if k := w.Kept; k != nil {
			// Changed while the window was open: kept (warning above).
			v := k.Value
			if n, err := strconv.ParseUint(v, 10, 64); err == nil {
				v = ui.Bytes(n)
			}
			rows[i][2], rows[i][3] = v, k.Source+" (kept)"
		}
	}
	out.NewTable(ui.Col{Name: "DATASET"}, ui.Col{Name: "PROPERTY"}, ui.Col{Name: "VALUE"}, ui.Col{Name: "SOURCE"}).Rows(rows)
	out.Println("")
	out.Println(ui.Plural(len(ws), "window") + " closed")
}
