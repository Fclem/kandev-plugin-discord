package bridge

import (
	"context"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"kandev-plugin-discord/server/config"
	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/health"
	"kandev-plugin-discord/server/store"
)

// Discord deletes an app's guild commands when its bot leaves the guild.
// After a re-invite the commands must be registered again.
func TestCommandsReturnAfterReinvite(t *testing.T) {
	h := newHarness(t)
	h.ready(t)
	assert.NotEmpty(t, h.api.Commands[guildID])
	delete(h.api.Commands, guildID)
	h.b.onGuildDelete(context.Background(), &discordgo.Guild{ID: guildID})
	h.b.onGuildCreate(context.Background(), &discordgo.Guild{ID: guildID}) // re-invited
	h.wait()
	h.b.reconcileAll()
	h.wait()
	assert.NotEmpty(t, h.api.Commands[guildID], "slash commands are registered again")
}

// The bot is kicked (GUILD_DELETE) and re-invited (GUILD_CREATE,
// no new READY). An operator posted in a quiet task channel meanwhile: the
// bot saw nothing. After the re-invite the message should be caught up
// (delivered or answered with ⚠️), like any message missed while offline.
func TestMessagePostedWhileKickedIsCaughtUpAfterReinvite(t *testing.T) {
	h := newHarness(t)
	h.addTask("1", "Fix login")
	h.ready(t)
	rec := h.channel(t, "1")
	g, _ := h.b.guild(wsID)
	member := &discordgo.Member{Roles: []string{g.OperatorRoleID}}
	author := &discordgo.User{ID: "500000000000000001", Username: "alice"}
	h.api.Members[author.ID] = member

	// Before the kick: a live message (the channel catches up once per READY).
	first := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(h.clock.Add(-3 * time.Minute)), ChannelID: rec.ChannelID, GuildID: guildID, Content: "before", Author: author, Member: member})
	h.b.onMessageCreate(context.Background(), &discordgo.MessageCreate{Message: first})
	h.wait()
	h.host.Sent = nil

	// Kicked: posted while the bot was out of the guild (no gateway event).
	missed := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(h.clock.Add(-2 * time.Minute)), ChannelID: rec.ChannelID, GuildID: guildID, Content: "while kicked", Author: author})

	h.b.onGuildDelete(context.Background(), &discordgo.Guild{ID: guildID})
	h.wait()
	h.b.onGuildCreate(context.Background(), &discordgo.Guild{ID: guildID})
	h.wait()
	assert.NotEmpty(t, h.host.Sent, "the missed message is delivered after the re-invite")

	// The next live message moves the cursor past the missed one for good.
	live := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(h.clock.Add(-time.Minute)), ChannelID: rec.ChannelID, GuildID: guildID, Content: "after", Author: author, Member: member})
	h.b.onMessageCreate(context.Background(), &discordgo.MessageCreate{Message: live})
	h.wait()
	var texts []string
	for _, s := range h.host.Sent {
		texts = append(texts, s.Text)
	}
	assert.Contains(t, texts, "alice (Discord): while kicked", "missed message delivered")
	assert.Equal(t, []string{"✅"}, h.api.ReactionsOn(missed.ID))
}

// Kicked bot: the reconnect's READY no longer lists the guild, so the card
// says the bot is not in the server; the next reconcile's failing
// provisioning must not flip it back to "member".
func TestKickedBotStaysReportedAsNotMember(t *testing.T) {
	h := newHarness(t)
	h.ready(t)
	ctx := context.Background()
	h.b.onReady(ctx, &discordgo.Ready{User: &discordgo.User{ID: botID}}) // reconnect: guild gone
	rec, _, err := h.st.Health(ctx)
	require.NoError(t, err)
	require.False(t, rec.Bindings[0].BotMember)

	missing := &discordapi.Error{Status: 403, Code: discordapi.CodeMissingAccess, Message: "Missing Access"}
	h.api.FailNext("GuildRoles", missing)
	h.api.FailNext("GuildChannels", missing)
	h.b.reconcileAll()
	h.wait()
	rec, _, err = h.st.Health(ctx)
	require.NoError(t, err)
	st := health.Status(rec, wsID)
	st.State = "connected"
	assert.False(t, st.BotMember, "the bot is still not a member")
}

// Manage Channels revoked while a task is created, then restored: the task
// should get its channel once provisioning works again (as a channel the
// bot lost access to does), and #kandev-status should say something.
func TestForbiddenCreationRecoversAfterPermissionsReturn(t *testing.T) {
	h := newHarness(t)
	h.ready(t)
	g, _ := h.b.guild(wsID)
	before := len(h.texts(g.StatusChannelID))
	h.addTask("1", "Fix login")
	h.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 403, Code: discordapi.CodeMissingPermissions, Message: "Missing Permissions"})
	h.event(t, "e1", "task.created", map[string]any{"task_id": "1"})
	rec := h.channel(t, "1")
	assert.Equal(t, store.StatusFailed, rec.Status)
	notes := h.texts(g.StatusChannelID)[before:]

	// Permission restored; time passes; periodic passes run.
	*h.clock = h.clock.Add(10 * 60 * 1e9)
	h.b.provisionAndReconcile(context.Background(), config.Binding{WorkspaceID: wsID, GuildID: guildID})
	h.wait()
	*h.clock = h.clock.Add(10 * 60 * 1e9)
	h.b.provisionAndReconcile(context.Background(), config.Binding{WorkspaceID: wsID, GuildID: guildID})
	h.wait()
	rec = h.channel(t, "1")
	assert.Equal(t, store.StatusActive, rec.Status, "the channel is created once Discord allows it")
	assert.NotEmpty(t, notes, "#kandev-status explains the missing channel")
}

// A task created while the bot is kicked: Discord answers 403 Missing
// Access. After the re-invite (GUILD_CREATE, provisioning succeeds) the
// task should get its channel without a plugin restart.
func TestTaskCreatedWhileKickedGetsAChannelAfterReinvite(t *testing.T) {
	h := newHarness(t)
	h.ready(t)
	h.addTask("1", "Fix login")
	missing := &discordapi.Error{Status: 403, Code: discordapi.CodeMissingAccess, Message: "Missing Access"}
	h.api.FailNext("GuildChannels", missing) // place() lists channels first
	h.event(t, "e1", "task.created", map[string]any{"task_id": "1"})
	assert.Equal(t, store.StatusFailed, h.channel(t, "1").Status)

	*h.clock = h.clock.Add(60 * 1e9)
	h.b.onGuildCreate(context.Background(), &discordgo.Guild{ID: guildID}) // re-invited
	h.wait()
	h.event(t, "e2", "task.updated", map[string]any{"task_id": "1"})
	rec := h.channel(t, "1")
	assert.Equal(t, store.StatusActive, rec.Status)
}

// A task created in Kandev but never started has no primary session; the
// Host answers Send with NotFound "task ... has no active session to
// message" (adapters_plugin_messenger.go resolveSession). The task still
// exists, so the reply must not say it does not.
func TestMessageToAnUnstartedTaskIsNotCalledDeleted(t *testing.T) {
	h := newHarness(t)
	h.addTask("1", "Fix login") // no sessions
	h.ready(t)
	rec := h.channel(t, "1")
	g, _ := h.b.guild(wsID)
	h.host.SendFn = func(taskID, _ string) (*pluginsdk.MessageDispatch, error) {
		return nil, status.Errorf(codes.NotFound, "task %q has no active session to message", taskID)
	}
	msg := &discordgo.Message{ID: h.api.NewID(), ChannelID: rec.ChannelID, GuildID: guildID, Content: "please start",
		Author: &discordgo.User{ID: "500000000000000001", Username: "alice"}, Member: &discordgo.Member{Roles: []string{g.OperatorRoleID}}}
	h.b.onMessageCreate(context.Background(), &discordgo.MessageCreate{Message: msg})
	h.wait()
	texts := h.texts(rec.ChannelID)
	last := texts[len(texts)-1]
	assert.NotContains(t, last, "no longer exists", "the task exists in Kandev")
}
