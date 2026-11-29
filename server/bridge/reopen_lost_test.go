package bridge

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/store"
)

func reopenLostSetup(t *testing.T) (*harness, string, string) {
	h := newHarness(t)
	h.addTask("1", "Fix login")
	h.ready(t)
	g, _ := h.b.guild(wsID)
	rec := h.channel(t, "1")
	archived := "2026-11-25T12:00:00Z"
	h.host.Tasks["1"].ArchivedAt = &archived
	h.event(t, "e1", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusArchived, h.channel(t, "1").Status)
	h.api.Hidden[rec.ChannelID] = true
	h.host.Tasks["1"].ArchivedAt = nil
	*h.clock = h.clock.Add(time.Minute)
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	got := h.channel(t, "1")
	require.Equal(t, store.StatusArchived, got.Status)
	require.False(t, got.AccessLostAt.IsZero())
	return h, rec.ChannelID, g.StatusChannelID
}

func countNotes(h *harness, statusID, sub string) int {
	n := 0
	for _, s := range h.texts(statusID) {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

// Access returns and the reopen succeeds at the retry point: the recovery
// is announced.
func TestReopenAfterLostAccessAnnouncesRecovery(t *testing.T) {
	h, ch, status := reopenLostSetup(t)
	delete(h.api.Hidden, ch)
	*h.clock = h.clock.Add(time.Minute)
	h.ready(t) // provisioning: new retry point, reconcile kicks the task
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status)
	h.event(t, "e3", "message.updated", map[string]any{"task_id": "1"})
	assert.Equal(t, 1, countNotes(h, status, "lost access to <#"+ch+">"))
	assert.Equal(t, 1, countNotes(h, status, "has access to <#"+ch+"> again"), "notes: %q", h.texts(status))
}

// Access returns while the task is closed again: a later reopen is not
// skipped as lost access.
func TestReopenAfterAccessReturnedWhileClosedIsImmediate(t *testing.T) {
	h, ch, _ := reopenLostSetup(t)
	archived := "2026-11-25T12:05:00Z"
	h.host.Tasks["1"].ArchivedAt = &archived
	*h.clock = h.clock.Add(time.Minute)
	h.event(t, "e3", "task.updated", map[string]any{"task_id": "1"})
	delete(h.api.Hidden, ch)
	*h.clock = h.clock.Add(time.Minute)
	h.ready(t) // retry point; reconcile converges the closed task's channel
	require.Zero(t, h.channel(t, "1").AccessLostAt, "reached while archived")

	h.host.Tasks["1"].ArchivedAt = nil
	*h.clock = h.clock.Add(time.Minute)
	h.event(t, "e4", "task.updated", map[string]any{"task_id": "1"})
	assert.Equal(t, store.StatusActive, h.channel(t, "1").Status, "reopen of a reachable channel skipped")
}

// A second outage after access returned (while closed) gets its own note.
func TestSecondOutageIsNoted(t *testing.T) {
	h, ch, status := reopenLostSetup(t)
	archived := "2026-11-25T12:05:00Z"
	h.host.Tasks["1"].ArchivedAt = &archived
	*h.clock = h.clock.Add(time.Minute)
	h.event(t, "e3", "task.updated", map[string]any{"task_id": "1"})
	delete(h.api.Hidden, ch)
	*h.clock = h.clock.Add(time.Minute)
	h.ready(t)
	// access lost again, then the task is reopened
	h.api.Hidden[ch] = true
	h.host.Tasks["1"].ArchivedAt = nil
	*h.clock = h.clock.Add(time.Minute)
	h.ready(t)
	h.event(t, "e4", "task.updated", map[string]any{"task_id": "1"})
	assert.Equal(t, 2, countNotes(h, status, "lost access to <#"+ch+">"), "notes: %q", h.texts(status))
}
