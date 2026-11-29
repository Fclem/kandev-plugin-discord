package bridge

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/store"
)

// A reopened task whose archived channel the bot cannot see is lost
// access: one note, and the reopen is retried at the next retry point,
// not on every task event.
func TestReopenOfAHiddenArchivedChannelIsLostAccess(t *testing.T) {
	h := newHarness(t)
	h.addTask("1", "Fix login")
	h.ready(t)
	g, _ := h.b.guild(wsID)
	rec := h.channel(t, "1")
	archived := "2026-11-25T12:00:00Z"
	h.host.Tasks["1"].ArchivedAt = &archived
	h.event(t, "e1", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusArchived, h.channel(t, "1").Status)

	h.api.Hidden[rec.ChannelID] = true // the bot loses view of the archived channel
	h.host.Tasks["1"].ArchivedAt = nil // the task is reopened
	h.api.ResetCalls()
	for i := range 10 {
		h.event(t, "ev"+string(rune('a'+i)), "message.updated", map[string]any{"task_id": "1"})
	}
	got := h.channel(t, "1")
	noted := false
	for _, n := range h.texts(g.StatusChannelID) {
		if strings.Contains(n, "<#"+rec.ChannelID+">") {
			noted = true
		}
	}
	assert.True(t, noted, "no #kandev-status note; status=%s lastError=%q accessLostAt=%v", got.Status, got.LastError, got.AccessLostAt)
	assert.LessOrEqual(t, len(h.api.CallsTo("ChannelEdit")), 1, "403 reopen edits for 10 task events: %d", len(h.api.CallsTo("ChannelEdit")))
}
