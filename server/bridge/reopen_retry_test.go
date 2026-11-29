package bridge

import (
	"context"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/store"
)

// When the reopen's edit applies but its record write is lost, messages
// posted in the now-writable channel are delivered after the retried
// reopen, which keeps the boundary the first attempt saved.
func TestRetriedReopenKeepsMessagesPostedToTheWritableChannel(t *testing.T) {
	h := newHarness(t)
	h.st = store.New(&lostReopenWrite{MemoryHost: h.mem})
	h.b = New(Deps{Config: h.b.cfg, API: h.api, Host: h.host, Store: h.st, Now: h.b.now})
	h.addTask("1", "Fix login")
	h.ready(t)
	ctx := context.Background()
	rec := h.channel(t, "1")
	g, _ := h.b.guild(wsID)
	author := &discordgo.User{ID: "500000000000000001", Username: "alice"}
	member := &discordgo.Member{Roles: []string{g.OperatorRoleID}}
	h.api.Members[author.ID] = member
	h.b.ensureCaughtUp(ctx, rec, g, "")

	archived := "2026-11-25T12:00:00Z"
	h.host.Tasks["1"].ArchivedAt = &archived
	h.event(t, "e1", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusArchived, h.channel(t, "1").Status)

	*h.clock = h.clock.Add(time.Hour)
	h.host.Tasks["1"].ArchivedAt = nil
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusArchived, h.channel(t, "1").Status, "the reopened record write was lost")

	// The channel is writable again in Discord; an operator posts.
	*h.clock = h.clock.Add(10 * time.Second)
	stored := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(*h.clock), ChannelID: rec.ChannelID, GuildID: guildID, Content: "please retry", Author: author})
	live := *stored
	live.Member = member
	h.b.onMessageCreate(ctx, &discordgo.MessageCreate{Message: &live})
	h.wait()

	// The retry (flushRetry later) reopens again; catch-up follows.
	*h.clock = h.clock.Add(time.Minute)
	h.event(t, "e3", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status)
	h.b.onChannelUpdate(&discordgo.Channel{ID: rec.ChannelID, GuildID: guildID})
	h.reconcile(t)
	h.wait()
	require.Len(t, h.host.Sent, 1, "a message posted to the reopened (writable) channel was never delivered")
}
