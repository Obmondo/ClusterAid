// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
)

const (
	// walNameLength is a WAL file's name: 8 hex digits each for the timeline, the log and the segment.
	walNameLength = 24

	// defaultWALSegmentSize is what Postgres uses unless the database was made with another size.
	defaultWALSegmentSize uint64 = 16 << 20

	// walUploadGrace is how long a running database gets to fill a hole: it uploads a few files at
	// once, so a newer one can land first.
	walUploadGrace = 10 * time.Minute
)

// baseBackup is one finished base backup.
type baseBackup struct {
	end time.Time

	// firstWAL to lastWAL is the WAL the backup can't start without. With firstWAL unset, its
	// backup.info doesn't say, and the WAL isn't checked.
	firstWAL, lastWAL string
	segmentSize       uint64
}

// timeRange is a span of time, both ends included.
type timeRange struct{ from, to time.Time }

// walArchive is the WAL in a database's folder.
type walArchive struct {
	// files is when each 24-digit WAL file was uploaded.
	files map[string]time.Time
	// newest is when the newest file of any kind was uploaded.
	newest time.Time
}

func readWALArchive(ctx context.Context, client awsServices.S3API, bucket, prefix string) (walArchive, error) {
	archive := walArchive{files: map[string]time.Time{}}
	err := listObjects(ctx, client, bucket, prefix, func(key string, modified time.Time) {
		modified = modified.UTC()
		if modified.After(archive.newest) {
			archive.newest = modified
		}
		// Without the compression's extension. History, .partial and .backup files aren't WAL to replay.
		name, extension, _ := strings.Cut(path.Base(key), ".")
		if len(name) == walNameLength && extension != "partial" && !strings.Contains(extension, "backup") {
			archive.files[name] = modified
		}
	})
	return archive, err
}

// walPosition is a WAL file's place in the order they're written, whatever its timeline: after a
// failover the new timeline goes on from the file the old one stopped in.
func walPosition(name string, segmentSize uint64) (uint64, bool) {
	if len(name) != walNameLength {
		return 0, false
	}
	log, logErr := strconv.ParseUint(name[8:16], 16, 32)
	segment, segmentErr := strconv.ParseUint(name[16:], 16, 32)
	if logErr != nil || segmentErr != nil {
		return 0, false
	}
	return log*((1<<32)/segmentSize) + segment, true
}

// walReach is how far the WAL goes on from one base backup without a gap.
type walReach struct {
	// usable is unset when a file the backup can't start without is missing.
	usable bool
	// until is when the last file before the gap was uploaded, or the newest file without a gap.
	until time.Time
	gap   bool
	last  uint64
}

func (a walArchive) reach(backup baseBackup, now time.Time) walReach {
	size := cmp.Or(backup.segmentSize, defaultWALSegmentSize)
	first, firstKnown := walPosition(backup.firstWAL, size)
	needed, neededKnown := walPosition(backup.lastWAL, size)
	if !firstKnown || !neededKnown {
		return walReach{usable: true, until: laterOf(backup.end, a.newest), last: ^uint64(0)}
	}

	uploaded := map[uint64]time.Time{}
	for name, at := range a.files {
		if position, ok := walPosition(name, size); ok {
			uploaded[position] = laterOf(at, uploaded[position])
		}
	}
	next := first
	for !uploaded[next].IsZero() {
		next++
	}
	if next <= needed {
		return walReach{gap: true, until: uploaded[max(next, 1)-1]}
	}

	reach := walReach{usable: true, until: laterOf(backup.end, uploaded[next-1]), last: next - 1}
	for position, at := range uploaded {
		if position > next && now.Sub(at) > walUploadGrace {
			reach.gap = true
		}
	}
	return reach
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// setRestorePoints works out the times the backups can restore, from the base backups and the WAL.
//
// CNPG restores a time from the newest base backup that ended before it. Without a time it takes the
// newest one and replays WAL until a file is missing, then starts the database: a gap doesn't fail
// that restore, it silently ends it early.
func (d *databaseInventory) setRestorePoints(backups []baseBackup, archive walArchive, now time.Time) {
	slices.SortFunc(backups, func(a, b baseBackup) int { return a.end.Compare(b.end) })

	var ranges []timeRange
	joined := false
	for i, backup := range backups {
		newest := i == len(backups)-1
		reach := archive.reach(backup, now)
		if newest && reach.gap {
			d.Gap = true
			d.NewestUnusable = !reach.usable
		}
		if !reach.usable {
			d.Unusable++
			joined = false
			continue
		}
		d.BaseBackups = append(d.BaseBackups, backup.end)

		until := reach.until
		reachesNext := false
		if !newest {
			next := backups[i+1]
			needed, known := walPosition(next.lastWAL, cmp.Or(next.segmentSize, defaultWALSegmentSize))
			reachesNext = !known || reach.last >= needed
			// A time from the next backup's end on is restored from that one.
			if before := next.end.Add(-time.Second); reachesNext || until.After(before) {
				until = before
			}
		}
		if joined {
			ranges[len(ranges)-1].to = until
		} else {
			ranges = append(ranges, timeRange{backup.end, until})
		}
		joined = reachesNext
	}
	slices.Reverse(d.BaseBackups)
	if len(ranges) == 0 {
		return
	}

	d.Earliest, d.Latest = ranges[0].from, ranges[len(ranges)-1].to
	for i := 1; i < len(ranges); i++ {
		d.Holes = append(d.Holes, timeRange{ranges[i-1].to, ranges[i].from})
	}
}

// reaches reports whether the backups can restore the database to a time.
func (d databaseInventory) reaches(target time.Time) bool {
	if target.Before(d.Earliest) || target.After(d.Latest) {
		return false
	}
	return !slices.ContainsFunc(d.Holes, func(hole timeRange) bool {
		return target.After(hole.from) && target.Before(hole.to)
	})
}

// reachNote says which times the backups can restore, as utc writes them.
func (d databaseInventory) reachNote(utc func(time.Time) string) string {
	note := "from " + utc(d.Earliest) + " to " + utc(d.Latest)
	for i, hole := range d.Holes {
		joint := ", but not between "
		if i > 0 {
			joint = " or between "
		}
		note += joint + utc(hole.from) + " and " + utc(hole.to)
	}
	return note
}
