package bridge

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"

	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/store"
)

// kickAPI is the fake with a kick: while kicked every guild call answers 403
// Missing Access; onGuildChannels runs once, after Discord answered the
// in-flight GuildChannels of a provisioning pass (the kick lands then).
type kickAPI struct {
	*discordapi.Fake
	kicked          atomic.Bool
	onGuildChannels atomic.Pointer[func()]
}

var missingAccess = &discordapi.Error{Status: 403, Code: discordapi.CodeMissingAccess, Message: "Missing Access"}

func (k *kickAPI) GuildRoles(ctx context.Context, g string) ([]*discordgo.Role, error) {
	if k.kicked.Load() {
		return nil, missingAccess
	}
	return k.Fake.GuildRoles(ctx, g)
}

func (k *kickAPI) GuildChannels(ctx context.Context, g string) ([]*discordgo.Channel, error) {
	if k.kicked.Load() {
		return nil, missingAccess
	}
	chs, err := k.Fake.GuildChannels(ctx, g)
	if fn := k.onGuildChannels.Swap(nil); fn != nil {
		(*fn)()
	}
	return chs, err
}

func (k *kickAPI) ChannelMessages(ctx context.Context, c string, limit int, after string) ([]*discordgo.Message, error) {
	if k.kicked.Load() {
		return nil, missingAccess
	}
	return k.Fake.ChannelMessages(ctx, c, limit, after)
}

func (k *kickAPI) MessageSendOnce(ctx context.Context, c string, d *discordgo.MessageSend, n string) (*discordgo.Message, error) {
	if k.kicked.Load() {
		return nil, missingAccess
	}
	return k.Fake.MessageSendOnce(ctx, c, d, n)
}

func (k *kickAPI) MessageSend(ctx context.Context, c string, d *discordgo.MessageSend) (*discordgo.Message, error) {
	if k.kicked.Load() {
		return nil, missingAccess
	}
	return k.Fake.MessageSend(ctx, c, d)
}

// The bot is kicked while a periodic provisioning pass is in flight (its
// last Discord call already answered). The GUILD_DELETE must still hold the
// workspace, and after the re-invite the message posted meanwhile must be
// caught up, as in TestMessagePostedWhileKickedIsCaughtUpAfterReinvite.
func TestKickDuringProvisioningKeepsTheHoldAndCatchesUp(t *testing.T) {
	h := newHarness(t)
	k := &kickAPI{Fake: h.api}
	h.b.api = k
	h.addTask("1", "Fix login")
	h.ready(t)
	rec := h.channel(t, "1")
	g, _ := h.b.guild(wsID)
	member := &discordgo.Member{Roles: []string{g.OperatorRoleID}}
	author := &discordgo.User{ID: "500000000000000001", Username: "alice"}
	h.api.Members[author.ID] = member
	ctx := context.Background()

	first := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(h.clock.Add(-3 * time.Minute)), ChannelID: rec.ChannelID, GuildID: guildID, Content: "before", Author: author, Member: member})
	h.b.onMessageCreate(ctx, &discordgo.MessageCreate{Message: first})
	h.wait()
	h.host.Sent = nil

	// Periodic pass; the kick (GUILD_DELETE on the gateway goroutine) lands
	// after its GuildChannels was answered, before it finished.
	kick := func() {
		k.kicked.Store(true)
		h.b.onGuildDelete(ctx, &discordgo.Guild{ID: guildID})
	}
	k.onGuildChannels.Store(&kick)
	h.b.reconcileAll()
	h.wait()

	_, held := h.b.guild(wsID)
	assert.False(t, held, "GUILD_DELETE holds the workspace")

	missed := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(h.clock.Add(-2 * time.Minute)), ChannelID: rec.ChannelID, GuildID: guildID, Content: "while kicked", Author: author})

	// Re-invited.
	k.kicked.Store(false)
	h.b.onGuildCreate(ctx, &discordgo.Guild{ID: guildID})
	h.wait()
	assert.Equal(t, []string{"✅"}, h.api.ReactionsOn(missed.ID), "the message posted while kicked is caught up")
}

// An admin removes the bot's view of a task channel. Discord then omits it
// from the guild listing (channel obfuscation): the reconcile must treat it
// as lost access, not as deleted, and catch it up when the view returns.
func TestHiddenChannelIsNotTakenForDeleted(t *testing.T) {
	h := newHarness(t)
	h.addTask("1", "Fix login")
	h.ready(t)
	rec := h.channel(t, "1")
	g, _ := h.b.guild(wsID)
	creates := len(h.api.CallsTo("GuildChannelCreate"))

	h.api.Hidden[rec.ChannelID] = true
	h.b.onChannelUpdate(&discordgo.Channel{ID: rec.ChannelID, GuildID: guildID, Name: "___hidden___"})
	h.wait()
	member := &discordgo.Member{Roles: []string{g.OperatorRoleID}}
	author := &discordgo.User{ID: "500000000000000001", Username: "alice"}
	h.api.Members[author.ID] = member
	missed := h.api.AddMessage(&discordgo.Message{ID: snowflakeAt(h.clock.Add(-time.Minute)), ChannelID: rec.ChannelID, GuildID: guildID, Content: "while hidden", Author: author})

	*h.clock = h.clock.Add(5 * time.Minute)
	h.b.reconcileAll()
	h.wait()
	assert.Len(t, h.api.CallsTo("GuildChannelCreate"), creates, "no second channel for the task")
	got := h.channel(t, "1")
	assert.Equal(t, rec.ChannelID, got.ChannelID, "the task keeps its channel")
	assert.Equal(t, store.StatusFailed, got.Status, "lost access")
	for _, text := range h.texts(g.StatusChannelID) {
		assert.False(t, strings.Contains(text, "deleted in Discord"), "status says: %s", text)
	}

	delete(h.api.Hidden, rec.ChannelID)
	h.b.onChannelUpdate(&discordgo.Channel{ID: rec.ChannelID, GuildID: guildID, Name: "kan-1-fix-login"})
	h.wait()
	*h.clock = h.clock.Add(5 * time.Minute)
	h.b.reconcileAll()
	h.wait()
	assert.Equal(t, store.StatusActive, h.channel(t, "1").Status)
	assert.Equal(t, []string{"✅"}, h.api.ReactionsOn(missed.ID), "the message posted while hidden is delivered")
}
