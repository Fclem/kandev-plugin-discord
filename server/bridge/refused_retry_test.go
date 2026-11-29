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

// A reopen that applied in Discord but whose record write was lost keeps
// its boundary when the retry is refused (403), so an operator message
// posted in the writable channel meanwhile is delivered once the reopen
// succeeds.
func TestMessageAfterAppliedReopenSurvivesARefusedRetry(t *testing.T) {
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

	// Reopen applies in Discord; the active record write is lost.
	h.host.Tasks["1"].ArchivedAt = nil
	*h.clock = h.clock.Add(time.Minute)
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	got := h.channel(t, "1")
	require.Equal(t, store.StatusArchived, got.Status)
	require.True(t, got.MoveUnconfirmed)
	require.Contains(t, g.TaskCategoryIDs, h.api.Channels[rec.ChannelID].ParentID, "Discord applied the reopen")

	// An operator replies in the now-writable channel (record still archived: dropped live).
	*h.clock = h.clock.Add(time.Minute)
	stored := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(*h.clock), ChannelID: rec.ChannelID, GuildID: guildID, Content: "please also fix logout", Author: author})
	live := *stored
	live.Member = member
	h.b.onMessageCreate(ctx, &discordgo.MessageCreate{Message: &live})
	h.wait()
	require.Empty(t, h.host.Sent)

	// The retry is refused: Manage Roles was removed.
	h.api.FailNext("ChannelEdit", &discordapi.Error{Status: 403, Code: 50013, Message: "Missing Permissions"})
	*h.clock = h.clock.Add(time.Minute)
	h.event(t, "e3", "task.updated", map[string]any{"task_id": "1"})
	require.Equal(t, store.StatusArchived, h.channel(t, "1").Status)

	// Permissions return; the retry point reopens.
	*h.clock = h.clock.Add(time.Minute)
	h.ready(t)
	require.Equal(t, store.StatusActive, h.channel(t, "1").Status)
	h.b.onChannelUpdate(&discordgo.Channel{ID: rec.ChannelID, GuildID: guildID})
	h.wait()
	var texts []string
	for _, s := range h.host.Sent {
		texts = append(texts, s.Text)
	}
	assert.NotEmpty(t, h.host.Sent, "the operator's message posted in the writable channel never reached the task")
}
