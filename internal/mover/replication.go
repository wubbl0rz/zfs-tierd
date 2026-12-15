package mover

import (
	"fmt"

	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/zfs"
)

// ReplicationStatus is the skip status of a tree member that looks like
// the target of zfs receive.
const ReplicationStatus = "replication_target"

// ReplicationTarget says why the tree member n looks like the target of
// a replication (zfs receive), "" if it does not. zfs
// rewrite changes such a filesystem after its newest snapshot: the next
// incremental receive fails ("destination has been modified"), or with
// receive -F rolls the move back, so the mover would move the same data
// every night; an interrupted resumable receive can no longer be resumed.
// sh (nil: unknown) holds the member's snapshots.
//
// Detected from the properties of the recursive zfs get and the snapshot
// list the plan reads anyway, no extra call:
//   - receive_resume_token set: a resumable receive was interrupted;
//   - unchanged since its newest snapshot (written=0) and a property with
//     source "received" (zfs send -p/-R, e.g. Proxmox storage
//     replication);
//   - unchanged since its newest snapshot and a snapshot that came with
//     the stream that created the member (Shared.Received; a plain
//     zfs send | zfs receive).
//
// written=0 keeps a dataset that was received once (a migration) and is
// in use now out: anything written since its last snapshot makes it a
// normal member, and a real target is never written between receives (an
// incremental receive would fail). Not detected: a target that got no
// properties and whose snapshots from the first full receive were all
// destroyed (e.g. pruned by syncoid); readonly=on (MemberSkip) and the
// docs (keep replication targets outside the tiered tree) cover it.
func ReplicationTarget(n zfs.TreeNode, sh *Shared) string {
	p := n.Props
	if t := p["receive_resume_token"].Value; t != "" && t != "-" {
		return "replication target: an interrupted zfs receive can be resumed (receive_resume_token is set); zfs rewrite would break the resume"
	}
	if p["written"].Value != "0" {
		return ""
	}
	for _, name := range zfs.TreePropNames {
		if p[name].Source == "received" {
			return fmt.Sprintf("replication target: property %s was received with zfs receive and nothing changed since its newest snapshot; "+
				"zfs rewrite would break the next incremental receive", name)
		}
	}
	if sh != nil && sh.Received != "" {
		return fmt.Sprintf("replication target: created by zfs receive (snapshot %s is older than the filesystem) and nothing changed since its newest snapshot; "+
			"zfs rewrite would break the next incremental receive", sh.Received)
	}
	return ""
}

// ReplicationFix is the fix for a replication target in the tree.
func ReplicationFix(member string) string {
	return "move the replication target outside the tiered tree, or: zfs set special_small_blocks=0 " + shell.Quote(member)
}
