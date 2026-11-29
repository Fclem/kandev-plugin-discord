package bridge

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/provision"
	"kandev-plugin-discord/server/store"
)

// An archive edit with an unknown outcome (502), then a close sync whose
// flushBeforeClose Converge sets RolesKey again: the retried archive still
// saves its intent, so a lost record write after Discord applied it is
// repaired when the task reopens.
func TestReopenAfterUnconfirmedArchiveThenLostWriteRestoresTheChannel(t *testing.T) {
	h := newHarness(t)
	h.st = store.New(&lostArchiveWrite{MemoryHost: h.mem})
	h.b = New(Deps{Config: h.b.cfg, API: h.api, Host: h.host, Store: h.st, Now: h.b.now})
	h.addTask("1", "Fix login")
	h.ready(t)
	rec := h.channel(t, "1")
	g, _ := h.b.guild(wsID)

	// Close #1: the archive edit's outcome is unknown.
	h.api.FailNext("ChannelEdit", &discordapi.Error{Status: 502, Message: "Bad Gateway"})
	archived := "2026-11-25T12:00:00Z"
	h.host.Tasks["1"].ArchivedAt = &archived
	h.event(t, "e1", "task.updated", map[string]any{"task_id": "1"})
	got := h.channel(t, "1")
	require.Equal(t, store.StatusActive, got.Status)
	require.True(t, got.MoveUnconfirmed)

	// Close #2: flushBeforeClose converges, the archive applies in Discord,
	// and the archived record write is lost.
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	got = h.channel(t, "1")
	require.Equal(t, store.StatusActive, got.Status, "the archived record write was lost")
	require.Equal(t, g.ArchiveCategoryIDs[0], h.api.Channels[rec.ChannelID].ParentID, "Discord applied the move")

	// The task is unarchived before another close sync.
	h.host.Tasks["1"].ArchivedAt = nil
	h.event(t, "e3", "task.updated", map[string]any{"task_id": "1"})
	h.reconcile(t)
	h.reconcile(t)

	got = h.channel(t, "1")
	assert.Equal(t, store.StatusActive, got.Status)
	ch := h.api.Channels[rec.ChannelID]
	assert.Contains(t, g.TaskCategoryIDs, ch.ParentID, "open task's channel still in the archive category")
	assert.True(t, provision.SameOverwrites(ch.PermissionOverwrites, provision.TaskOverwrites(provision.RolesOf(g, botID))), "open task's channel still read-only for operators")
}
