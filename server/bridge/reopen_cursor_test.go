package bridge

import (
	"context"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/store"
)

// A message an admin posts in the read-only archived channel (the
// overwrites do not bind administrators) is not delivered while archived,
// and not on reopen either: the reopen moves the inbound cursor to its
// time, so the catch-up skips it.
func TestMessagePostedWhileArchivedIsNotDeliveredOnReopen(t *testing.T) {
	h := newHarness(t)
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

	*h.clock = h.clock.Add(time.Minute)
	stored := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(*h.clock), ChannelID: rec.ChannelID, GuildID: guildID, Content: "posted in the archive", Author: author})
	live := *stored
	live.Member = member
	h.b.onMessageCreate(ctx, &discordgo.MessageCreate{Message: &live})
	h.wait()
	require.Empty(t, h.host.Sent, "dropped while archived")

	*h.clock = h.clock.Add(5 * time.Minute)
	h.host.Tasks["1"].ArchivedAt = nil
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status)
	// Discord sends CHANNEL_UPDATE for the reopen's channel edit.
	h.b.onChannelUpdate(&discordgo.Channel{ID: rec.ChannelID, GuildID: guildID})
	h.wait()
	assert.Empty(t, h.host.Sent, "a message posted to the archived channel reached the task after reopen")
	for _, m := range h.api.SentMessages(rec.ChannelID) {
		if m.MessageReference != nil {
		}
	}
}

// The same message older than the catch-up age gets no false "bridge was
// offline" reply on reopen.
func TestOldArchivedMessageGetsNoOfflineReply(t *testing.T) {
	h := newHarness(t)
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
	*h.clock = h.clock.Add(time.Minute)
	stored := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(*h.clock), ChannelID: rec.ChannelID, GuildID: guildID, Content: "posted in the archive", Author: author})
	live := *stored
	live.Member = member
	h.b.onMessageCreate(ctx, &discordgo.MessageCreate{Message: &live})
	h.wait()

	*h.clock = h.clock.Add(2 * time.Hour)
	h.host.Tasks["1"].ArchivedAt = nil
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	h.b.onChannelUpdate(&discordgo.Channel{ID: rec.ChannelID, GuildID: guildID})
	h.wait()
	for _, m := range h.api.SentMessages(rec.ChannelID) {
		assert.Nil(t, m.MessageReference, "bot replied to an archived-period message: %q", m.Content)
	}
}
