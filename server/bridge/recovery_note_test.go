package bridge

import (
	"strings"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/store"
)

// The recovery of a lost-access channel is announced in #kandev-status
// (plan.md round 8: "one note per outage and one when access returns").
func TestRecoveryIsAnnounced(t *testing.T) {
	h := newHarness(t)
	h.addTask("1", "Fix login")
	h.ready(t)
	rec := h.channel(t, "1")
	g, _ := h.b.guild(wsID)
	h.host.AddMessage(pluginsdk.Message{ID: "m1", TaskID: "1", AuthorType: "agent", Type: "message", Content: "answer", CreatedAt: "2026-11-25T12:00:01Z"})
	h.api.FailNext("MessageSend", &discordapi.Error{Status: 403, Code: 50001, Message: "Missing Access"})
	h.event(t, "e1", "turn.completed", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusFailed, h.channel(t, "1").Status)

	*h.clock = h.clock.Add(time.Minute)
	h.ready(t)
	h.reconcile(t)
	h.reconcile(t)
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status)
	require.Contains(t, h.texts(rec.ChannelID), "answer", "mirroring resumed")
	recovered := false
	for _, n := range h.texts(g.StatusChannelID) {
		if strings.Contains(n, "has access to <#"+rec.ChannelID+"> again") {
			recovered = true
		}
	}
	assert.True(t, recovered, "recovery note missing; notes: %q", h.texts(g.StatusChannelID))
}
