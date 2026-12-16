package mover

// Action says what happens (dry run) or happened (run) to a file.
type Action string

const (
	ActMove      Action = "move"
	ActCorrect   Action = "correct"
	ActSkip      Action = "skip"
	ActMoved     Action = "moved"
	ActCorrected Action = "corrected"
	ActFailed    Action = "failed"
)

// One-word reasons of a file outcome beyond the skip reasons.
const (
	WhyPartial = "partial" // only the SSD ranges are rewritten
	WhyWindow  = "window"  // changed while a window was open (correction)
	WhyStopped = "stopped" // the run ended before the file was reached
	WhyGone    = "gone"    // deleted before the correction
	// WhyUnchecked: the open-file check of its batch failed.
	WhyUnchecked = "unchecked"
)

// FileOutcome is one line of a file table.
type FileOutcome struct {
	Rel    string // path as shown (Member.Show): relative to the root's mountpoint, or "<member>:<path>"
	Size   int64  // file size
	SSD    uint64 // bytes on the SSD (0 for corrections)
	Action Action
	Reason string // one word, "" if none

	key key // to merge plan skips with corrections
}

// Word returns the one-word form of a skip reason for tables.
func (r Reason) Word() string {
	switch r {
	case SkipYoung:
		return "young"
	case SkipSmall:
		return "small"
	case SkipLarge:
		return "large"
	case SkipOpen:
		return "open"
	case SkipChanged:
		return "changed"
	case SkipUnparseable:
		return "unparseable"
	case SkipIndirect:
		return "indirect"
	case SkipLinkUnread:
		return "link unreadable"
	case SkipSpace:
		return "no space"
	case SkipBlockCloned:
		return "cloned"
	case SkipKept:
		return "held on SSD"
	case SkipBudget:
		return "budget"
	case SkipInMetadata:
		return "in metadata"
	case SkipSharedSnapshot:
		return "in snapshot"
	case SkipSharedClone:
		return "in clone origin"
	case SkipAppendOnly:
		return "append-only"
	case SkipQuota:
		return "quota full"
	case SkipPermission, SkipAccess:
		return "no access"
	case SkipReadOnly:
		return "read-only"
	case SkipMountChanged:
		return "remounted"
	}
	return string(r) // pinned, immutable
}

func moveOutcome(c *Candidate, a Action) FileOutcome {
	o := FileOutcome{Rel: c.shown(), Size: c.Size, SSD: c.Bytes, Action: a}
	if !c.Whole() {
		o.Reason = WhyPartial
	}
	return o
}

func correctOutcome(c *Candidate, a Action) FileOutcome {
	o := FileOutcome{Rel: c.shown(), Size: c.Size, Action: a, Reason: c.Why.Word(), key: c.key()}
	switch c.Why {
	case "":
		o.Reason = WhyWindow
	case WhyToSSD:
		// move --to ssd: a move, rewritten like a correction.
		o.Reason, o.SSD = "", c.Bytes
		switch a {
		case ActCorrect:
			o.Action = ActMove
		case ActCorrected:
			o.Action = ActMoved
		}
		if !c.Whole() && c.Size > 0 && c.Bytes < uint64(c.Size) {
			o.Reason = WhyPartial
		}
	}
	return o
}

// Progress is reported after each batch of a run.
type Progress struct {
	Done, Total uint64 // bytes moved so far / planned
	Windows     int
}
