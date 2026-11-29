package bridge

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/provision"
	"kandev-plugin-discord/server/store"
)

func heldCloseSetup(t *testing.T) (*harness, store.Channel) {
	h := newHarness(t)
	h.st = store.New(&lostArchiveWrite{MemoryHost: h.mem})
	h.b = New(Deps{Config: h.b.cfg, API: h.api, Host: h.host, Store: h.st, Now: h.b.now})
	h.addTask("1", "Fix login")
	h.ready(t)
	rec := h.channel(t, "1")
	g, _ := h.b.guild(wsID)
	archived := "2026-11-25T12:00:00Z"
	h.host.Tasks["1"].ArchivedAt = &archived
	h.event(t, "e1", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status, "archived write lost")
	require.Equal(t, g.ArchiveCategoryIDs[0], h.api.Channels[rec.ChannelID].ParentID)
	return h, rec
}

func heldCloseCheck(t *testing.T, h *harness, rec store.Channel) {
	g, _ := h.b.guild(wsID)
	h.host.Tasks["1"].ArchivedAt = nil
	h.event(t, "e3", "task.updated", map[string]any{"task_id": "1"})
	h.reconcile(t)
	h.reconcile(t)
	got := h.channel(t, "1")
	ch := h.api.Channels[rec.ChannelID]
	assert.Equal(t, store.StatusActive, got.Status)
	assert.True(t, provision.SameOverwrites(ch.PermissionOverwrites, provision.TaskOverwrites(provision.RolesOf(g, botID))))
	assert.Contains(t, g.TaskCategoryIDs, ch.ParentID, "open task's channel stays in the archive category")
	assert.False(t, got.MoveUnconfirmed, "MoveUnconfirmed never cleared")
}

// Lost archive write, then a close sync held after flushBeforeClose's
// Converge (Host ListSessions fails), then the task reopens.
func TestHeldCloseThenReopenMovesTheChannelBack_Sessions(t *testing.T) {
	h, rec := heldCloseSetup(t)
	h.host.SessionsErr = errors.New("host unavailable")
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	h.host.SessionsErr = nil
	heldCloseCheck(t, h, rec)
}

// Same, with the close's listing failing (502) after the flush.
func TestHeldCloseThenReopenMovesTheChannelBack_Listing(t *testing.T) {
	h, rec := heldCloseSetup(t)
	h.api.FailNext("GuildChannels", &discordapi.Error{Status: 502, Message: "Bad Gateway"})
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	heldCloseCheck(t, h, rec)
}

// Persists across READY (restart-like) and reconciles.
func TestHeldCloseThenReopenMovesTheChannelBack_Persists(t *testing.T) {
	h, rec := heldCloseSetup(t)
	h.host.SessionsErr = errors.New("host unavailable")
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	h.host.SessionsErr = nil
	h.host.Tasks["1"].ArchivedAt = nil
	h.event(t, "e3", "task.updated", map[string]any{"task_id": "1"})
	for i := 0; i < 3; i++ {
		h.ready(t)
		h.reconcile(t)
	}
	g, _ := h.b.guild(wsID)
	assert.False(t, h.channel(t, "1").MoveUnconfirmed)
	assert.Contains(t, g.TaskCategoryIDs, h.api.Channels[rec.ChannelID].ParentID, "open task's channel stays in the archive category")
}
