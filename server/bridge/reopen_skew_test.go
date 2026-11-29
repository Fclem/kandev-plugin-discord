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

// With Kandev's clock 30 s ahead of Discord's, an operator reply 10 s
// after a reopen is delivered: the reopen boundary comes from Discord's
// last message ID, not from Kandev's clock.
func TestLiveMessageAfterReopenSurvivesClockSkew(t *testing.T) {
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

	*h.clock = h.clock.Add(time.Hour)
	h.host.Tasks["1"].ArchivedAt = nil
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status)
	h.b.onChannelUpdate(&discordgo.Channel{ID: rec.ChannelID, GuildID: guildID})
	h.wait()

	// Discord time = Kandev time - 30 s; posted 10 s after the reopen.
	discordNow := h.clock.Add(-30 * time.Second).Add(10 * time.Second)
	*h.clock = h.clock.Add(10 * time.Second)
	stored := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(discordNow), ChannelID: rec.ChannelID, GuildID: guildID, Content: "please retry", Author: author})
	live := *stored
	live.Member = member
	h.b.onMessageCreate(ctx, &discordgo.MessageCreate{Message: &live})
	h.wait()
	require.Len(t, h.host.Sent, 1, "a message posted after the reopen was silently dropped")
	assert.NotEmpty(t, h.api.CallsTo("ReactionAdd"), "no reaction either")
}
