package bridge

import (
	"context"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/store"
)

// A message posted in the archived (read-only) channel is not delivered
// when the reopen first fails because the bot cannot see the channel (403)
// and succeeds at the next retry point: the refused attempt confirms
// nothing moved, so the retry reads the boundary again.
func TestArchivedMessageNotDeliveredAfterLostAccessReopen(t *testing.T) {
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

	// An admin posts in the archived channel; dropped while archived.
	*h.clock = h.clock.Add(time.Minute)
	stored := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(*h.clock), ChannelID: rec.ChannelID, GuildID: guildID, Content: "posted in the archive", Author: author})
	live := *stored
	live.Member = member
	h.b.onMessageCreate(ctx, &discordgo.MessageCreate{Message: &live})
	h.wait()
	require.Empty(t, h.host.Sent)

	// The bot loses view of the archived channel; the task is reopened.
	h.api.Hidden[rec.ChannelID] = true
	h.host.Tasks["1"].ArchivedAt = nil
	*h.clock = h.clock.Add(time.Minute)
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	got := h.channel(t, "1")
	require.Equal(t, store.StatusArchived, got.Status)
	require.False(t, got.AccessLostAt.IsZero())

	// Access returns; the retry point reopens the channel.
	delete(h.api.Hidden, rec.ChannelID)
	*h.clock = h.clock.Add(time.Minute)
	h.ready(t)
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status)
	h.b.onChannelUpdate(&discordgo.Channel{ID: rec.ChannelID, GuildID: guildID})
	h.wait()
	assert.Empty(t, h.host.Sent, "a message posted to the archived channel reached the task after the reopen")
}

// The bot can see the archived channel but its first reopen edit is
// refused (403: Manage Roles removed): messages admins post in the still
// read-only channel before the retry succeeds do not reach the task.
func TestArchivedMessageNotDeliveredAfterRefusedReopenEdit(t *testing.T) {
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

	h.api.FailNext("ChannelEdit", &discordapi.Error{Status: 403, Code: 50013, Message: "Missing Permissions"})
	h.host.Tasks["1"].ArchivedAt = nil
	*h.clock = h.clock.Add(time.Minute)
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	got := h.channel(t, "1")
	require.Equal(t, store.StatusArchived, got.Status)
	require.False(t, got.AccessLostAt.IsZero())

	// While still archived (read-only), an admin posts.
	*h.clock = h.clock.Add(time.Minute)
	stored := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(*h.clock), ChannelID: rec.ChannelID, GuildID: guildID, Content: "posted in the archive", Author: author})
	live := *stored
	live.Member = member
	h.b.onMessageCreate(ctx, &discordgo.MessageCreate{Message: &live})
	h.wait()
	require.Empty(t, h.host.Sent)

	*h.clock = h.clock.Add(time.Minute)
	h.ready(t)
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status)
	h.b.onChannelUpdate(&discordgo.Channel{ID: rec.ChannelID, GuildID: guildID})
	h.wait()
	assert.Empty(t, h.host.Sent, "a message posted to the archived channel reached the task after the reopen")
}
