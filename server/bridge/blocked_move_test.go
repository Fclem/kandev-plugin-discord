package bridge

import (
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/store"
)

// An open task whose channel sits outside the task categories with unknown
// overwrites, at the 500-channel limit, is made writable where it is
// instead of asking Discord for a rollover category every minute.
func TestBlockedActiveMoveDoesNotRetryEveryMinute(t *testing.T) {
	h := newHarness(t)
	h.st = store.New(&lostArchiveWrite{MemoryHost: h.mem})
	h.b = New(Deps{Config: h.b.cfg, API: h.api, Host: h.host, Store: h.st, Now: h.b.now})
	h.addTask("1", "Fix login")
	h.ready(t)
	g, _ := h.b.guild(wsID)

	archived := "2026-11-25T12:00:00Z"
	h.host.Tasks["1"].ArchivedAt = &archived
	h.event(t, "e1", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status, "the archived record write was lost")

	// The server reaches 500 channels; the task category is full.
	for range 50 {
		h.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: g.TaskCategoryIDs[0], Type: discordgo.ChannelTypeGuildText})
	}
	full := &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels}
	for range 20 {
		h.api.FailNext("GuildChannelCreate", full)
	}
	h.host.Tasks["1"].ArchivedAt = nil
	h.api.ResetCalls()
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	got := h.channel(t, "1")
	assert.Equal(t, store.StatusActive, got.Status)
	assert.NotEmpty(t, got.RolesKey, "overwrites converged where the channel is")
	for range 3 {
		*h.clock = h.clock.Add(time.Minute)
		h.b.Kick("1") // what a one-minute fence retry would do
		h.wait()
	}
	assert.LessOrEqual(t, len(h.api.CallsTo("GuildChannelCreate")), 1, "refused rollover creates in 4 minutes: %d", len(h.api.CallsTo("GuildChannelCreate")))
}
