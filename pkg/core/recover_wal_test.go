// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

func TestWALPosition(t *testing.T) {
	const size = defaultWALSegmentSize
	last, ok := walPosition("0000000100000000000000FF", size)
	require.True(t, ok)
	next, ok := walPosition("000000020000000100000000", size)
	require.True(t, ok)
	assert.Equal(t, last+1, next, "the next log, on a new timeline")

	bigSegments, _ := walPosition("000000010000000100000000", 64<<20)
	assert.Equal(t, uint64(64), bigSegments)

	for _, name := range []string{"", "00000002", "00000001000000000000000G"} {
		_, ok := walPosition(name, size)
		assert.False(t, ok, name)
	}
}

// walInventory reads Keycloak's folder with a base backup at the start of each day from the 20th,
// at WAL file 10, 20, and so on, which needs that file and the next. Each number in wal is a file,
// uploaded that many hours after the 19th at 14:00: file 10 at midnight, and so on.
func walInventory(t *testing.T, backups int, wal []int) databaseInventory {
	t.Helper()
	useRecoveryConfig(t, "42.1.0")
	const folder = "cnpg/keycloak/revision-2/"
	first := mustUTC(t, "2026-12-20T00:00:00Z")
	objects := map[string]fakeObject{
		folder + "wals/00000002.history": {modified: first},
	}
	for i := range backups {
		end := first.Add(time.Duration(i) * 10 * time.Hour)
		objects[fmt.Sprintf("%sbase/%d/backup.info", folder, i)] = fakeObject{
			body: backupInfo("DONE", end.Format(barmanTimeLayout)) +
				fmt.Sprintf("begin_wal=0000000100000000%08X\nend_wal=0000000100000000%08X\n", 10*(i+1), 10*(i+1)+1),
		}
	}
	for _, number := range wal {
		objects[fmt.Sprintf("%swals/0000000100000000/0000000100000000%08X.gz", folder, number)] = fakeObject{
			modified: first.Add(time.Duration(number-10) * time.Hour),
		}
	}
	inventory, err := readDatabaseInventory(context.Background(), &fakeBucket{objects: objects},
		backedUpDatabase{constants.PostgresInstanceKeycloak, constants.NamespaceKeycloak}, 2)
	require.NoError(t, err)
	return inventory
}

func files(from, to int) []int {
	var numbers []int
	for number := from; number <= to; number++ {
		numbers = append(numbers, number)
	}
	return numbers
}

func TestRestorePointsFollowTheWAL(t *testing.T) {
	at := func(file int) time.Time {
		return mustUTC(t, "2026-12-20T00:00:00Z").Add(time.Duration(file-10) * time.Hour)
	}

	t.Run("no gap", func(t *testing.T) {
		inventory := walInventory(t, 2, files(10, 25))
		assert.False(t, inventory.Gap)
		assert.Empty(t, inventory.Holes)
		assert.Len(t, inventory.BaseBackups, 2)
		assert.Equal(t, at(10), inventory.Earliest)
		assert.Equal(t, at(25), inventory.Latest)
	})

	t.Run("a gap after the newest backup", func(t *testing.T) {
		inventory := walInventory(t, 2, append(files(10, 23), 25, 26))
		assert.True(t, inventory.Gap)
		assert.False(t, inventory.NewestUnusable)
		assert.Equal(t, at(23), inventory.Latest, "Postgres stops at the missing file")
		assert.False(t, inventory.reaches(at(25)))
	})

	t.Run("a gap between two backups", func(t *testing.T) {
		inventory := walInventory(t, 2, append(files(10, 14), files(17, 25)...))
		assert.False(t, inventory.Gap, "the newest backup is after it")
		assert.Equal(t, []timeRange{{at(14), at(20)}}, inventory.Holes)
		assert.Equal(t, at(25), inventory.Latest)
		assert.True(t, inventory.reaches(at(13)))
		assert.False(t, inventory.reaches(at(16)))
		assert.True(t, inventory.reaches(at(20)))
	})

	t.Run("the newest backup misses a file it needs", func(t *testing.T) {
		inventory := walInventory(t, 2, append(files(10, 20), files(22, 25)...))
		assert.True(t, inventory.Gap)
		assert.True(t, inventory.NewestUnusable)
		assert.Equal(t, 1, inventory.Unusable)
		assert.Equal(t, []time.Time{at(10)}, inventory.BaseBackups)
		assert.Equal(t, at(20).Add(-time.Second), inventory.Latest, "a later time is restored from the unusable backup")
	})

	t.Run("an older backup misses a file it needs", func(t *testing.T) {
		inventory := walInventory(t, 3, append(files(10, 20), files(22, 35)...))
		assert.False(t, inventory.Gap)
		assert.Equal(t, []timeRange{{at(20).Add(-time.Second), at(30)}}, inventory.Holes)
	})

	t.Run("no backup has its files", func(t *testing.T) {
		inventory := walInventory(t, 1, files(12, 14))
		assert.False(t, inventory.Restorable())
		assert.Equal(t, 1, inventory.Unusable)
		assert.Contains(t, backupsNote(inventory), "has all the log files it needs")
	})
}

// A running database uploads a few files at once, so a newer one can land first.
func TestAHoleThatIsStillFillingIsNoGap(t *testing.T) {
	now := mustUTC(t, "2026-12-20T12:00:00Z")
	name := func(number int) string { return fmt.Sprintf("0000000100000000%08X", number) }
	backup := baseBackup{end: now.Add(-time.Hour), firstWAL: name(1), lastWAL: name(1)}
	archive := walArchive{files: map[string]time.Time{name(1): now.Add(-time.Hour), name(3): now.Add(-time.Minute)}}

	assert.False(t, archive.reach(backup, now).gap)
	assert.True(t, archive.reach(backup, now.Add(time.Hour)).gap)
}

func TestScreensWithAGap(t *testing.T) {
	inventory := restorableInventory(t)
	inventory.Gap = true
	now := mustUTC(t, "2026-12-23T20:43:00Z")
	var picked restorePoint

	view := focusedView(restorePointQuestion(inventory, now, &picked))
	t.Log("\n" + view)
	assert.Contains(t, view, "> Before the gap  23 Dec 10:41")
	assert.Contains(t, view, "any second from 20 Dec 02:00 to 23 Dec 10:41")
	assert.Contains(t, view, "Log files are missing after 23 Dec 10:41")
	assert.NotContains(t, view, "Latest")

	options := restorePointOptions(inventory, now)
	assert.Equal(t, restorePoint{kind: restoreLatest}, options[0].Value, "without a time, Postgres replays up to the gap")
	assert.Equal(t, "before the gap, 23 Dec 10:41 UTC", newDatabaseRestore(inventory, restoreLatest).describe())

	inventory.NewestUnusable = true
	options = restorePointOptions(inventory, now)
	assert.Equal(t, restorePoint{kind: restoreAtTime, at: inventory.Latest}, options[0].Value, "without a time, CNPG takes the unusable backup")

	useRecoveryConfig(t, "42.1.0")
	asked := stubDatabaseQuestions(t, true, now)
	_, err := newRecoveryPlan([]databaseInventory{inventory}, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"keycloak 1 of 1"}, *asked, "never all to the latest")
}

func TestParseTargetTimeInAHole(t *testing.T) {
	inventory := restorableInventory(t)
	inventory.Holes = []timeRange{{mustUTC(t, "2026-12-20T10:00:00Z"), mustUTC(t, "2026-12-21T02:00:30Z")}}

	_, err := parseTargetTime("2026-12-20 12:00:00", inventory)
	require.ErrorContains(t, err, "but not between 2026-12-20 10:00:00 UTC and 2026-12-21 02:00:30 UTC")
	_, err = parseTargetTime("2026-12-21 02:00:30", inventory)
	require.NoError(t, err)
}
