package bridge

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/provision"
	"kandev-plugin-discord/server/store"
)

// lostArchiveWrite fails the first write of task 1's record as archived,
// like a Host outage (or a restart) right after Discord applied the move.
type lostArchiveWrite struct {
	*store.MemoryHost
	failed atomic.Bool
}

func (f *lostArchiveWrite) SetState(ctx context.Context, scope, scopeID, key string, v map[string]any) error {
	if scope+"/"+scopeID+"/"+key == "task/1/channel" && v["status"] == store.StatusArchived && f.failed.CompareAndSwap(false, true) {
		return errors.New("host unavailable")
	}
	return f.MemoryHost.SetState(ctx, scope, scopeID, key, v)
}

func TestReopenAfterALostArchiveWriteRestoresTheChannel(t *testing.T) {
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
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status, "the archived record write was lost")
	require.Equal(t, g.ArchiveCategoryIDs[0], h.api.Channels[rec.ChannelID].ParentID, "Discord applied the move")

	// The task is unarchived before the next sync.
	h.host.Tasks["1"].ArchivedAt = nil
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	h.reconcile(t)
	h.reconcile(t)

	got := h.channel(t, "1")
	assert.Equal(t, store.StatusActive, got.Status)
	ch := h.api.Channels[rec.ChannelID]
	assert.Contains(t, g.TaskCategoryIDs, ch.ParentID, "open task's channel still in the archive category")
	assert.True(t, provision.SameOverwrites(ch.PermissionOverwrites, provision.TaskOverwrites(provision.RolesOf(g, botID))), "open task's channel still read-only for operators")
}

// lostReopenWrite fails the first write of task 1's record as active after
// it was archived.
type lostReopenWrite struct {
	*store.MemoryHost
	archived, failed atomic.Bool
}

func (f *lostReopenWrite) SetState(ctx context.Context, scope, scopeID, key string, v map[string]any) error {
	if scope+"/"+scopeID+"/"+key == "task/1/channel" {
		if v["status"] == store.StatusArchived {
			f.archived.Store(true)
		}
		if v["status"] == store.StatusActive && f.archived.Load() && f.failed.CompareAndSwap(false, true) {
			return errors.New("host unavailable")
		}
	}
	return f.MemoryHost.SetState(ctx, scope, scopeID, key, v)
}

func TestCloseAfterALostReopenWriteMakesTheChannelReadOnly(t *testing.T) {
	h := newHarness(t)
	h.st = store.New(&lostReopenWrite{MemoryHost: h.mem})
	h.b = New(Deps{Config: h.b.cfg, API: h.api, Host: h.host, Store: h.st, Now: h.b.now})
	h.addTask("1", "Fix login")
	h.ready(t)
	rec := h.channel(t, "1")
	g, _ := h.b.guild(wsID)

	archived := "2026-11-25T12:00:00Z"
	h.host.Tasks["1"].ArchivedAt = &archived
	h.event(t, "e1", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusArchived, h.channel(t, "1").Status)

	h.host.Tasks["1"].ArchivedAt = nil
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusArchived, h.channel(t, "1").Status, "the reopened record write was lost")
	require.Equal(t, g.TaskCategoryIDs[0], h.api.Channels[rec.ChannelID].ParentID, "Discord applied the reopen")

	// Archived again before the next sync.
	h.host.Tasks["1"].ArchivedAt = &archived
	h.event(t, "e3", "task.updated", map[string]any{"task_id": "1"})
	h.reconcile(t)
	h.reconcile(t)

	assert.Equal(t, store.StatusArchived, h.channel(t, "1").Status)
	ch := h.api.Channels[rec.ChannelID]
	assert.True(t, provision.SameOverwrites(ch.PermissionOverwrites, provision.ReadOnlyOverwrites(provision.RolesOf(g, botID))), "closed task's channel still writable by operators")
}
