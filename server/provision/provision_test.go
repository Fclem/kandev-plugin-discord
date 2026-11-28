package provision

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/commands"
	"kandev-plugin-discord/server/config"
	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/store"
)

const (
	guildID = "223456789012345678"
	appID   = "123456789012345678"
)

func input(viewer string) Input {
	return Input{
		Binding:      config.Binding{WorkspaceID: "ws", GuildID: guildID},
		Config:       config.Config{ApplicationID: appID, OperatorRoleName: "Kandev Operator", ViewerRoleName: viewer},
		BotUserID:    "900000000000000001",
		Commands:     commands.Definitions(),
		CommandsHash: commands.DefinitionsHash(appID),
		Now:          time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC),
	}
}

func TestProvisionCreatesEverythingOnceThenNothing(t *testing.T) {
	ctx := context.Background()
	api := discordapi.NewFake()
	st := store.New(store.NewMemoryHost())

	rec, err := Provision(ctx, api, st, input("Watchers"))
	require.NoError(t, err)
	assert.Len(t, api.CallsTo("GuildRoleCreate"), 2)
	assert.Len(t, api.CallsTo("GuildChannelCreate"), 3)
	assert.Len(t, api.CallsTo("BulkOverwriteGuildCommands"), 1)
	assert.Len(t, api.Commands[guildID], 5)
	assert.NotEmpty(t, rec.OperatorRoleID)
	assert.NotEmpty(t, rec.ViewerRoleID)
	require.Len(t, rec.TaskCategoryIDs, 1)
	require.Len(t, rec.ArchiveCategoryIDs, 1)
	assert.NotEmpty(t, rec.StatusChannelID)

	tasks := api.Channels[rec.TaskCategoryIDs[0]]
	assert.Equal(t, TaskCategoryName, tasks.Name)
	assert.True(t, SameOverwrites(tasks.PermissionOverwrites, TaskOverwrites(RolesOf(rec, "900000000000000001"))))
	everyone := tasks.PermissionOverwrites[0]
	assert.Equal(t, guildID, everyone.ID)
	assert.Equal(t, discordapi.PermViewChannel, everyone.Deny)

	stored, ok, err := st.Guild(ctx, "ws")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rec, stored)

	api.ResetCalls()
	again, err := Provision(ctx, api, st, input("Watchers"))
	require.NoError(t, err)
	assert.Equal(t, rec, again)
	assert.Equal(t, 0, api.Mutations(), "second run mutates nothing: %v", api.Calls())
}

func TestProvisionReusesExistingObjectsByName(t *testing.T) {
	ctx := context.Background()
	api := discordapi.NewFake()
	api.Roles[guildID] = []*discordgo.Role{{ID: "300000000000000001", Name: "Kandev Operator"}}
	cat := api.AddChannel(&discordgo.Channel{GuildID: guildID, Name: TaskCategoryName, Type: discordgo.ChannelTypeGuildCategory})
	st := store.New(store.NewMemoryHost())

	rec, err := Provision(ctx, api, st, input(""))
	require.NoError(t, err)
	assert.Equal(t, "300000000000000001", rec.OperatorRoleID)
	assert.Equal(t, []string{cat.ID}, rec.TaskCategoryIDs)
	assert.Empty(t, api.CallsTo("GuildRoleCreate"))
	assert.Len(t, api.CallsTo("ChannelEdit"), 1, "existing category gets the plugin's overwrites")
	assert.Len(t, api.CallsTo("GuildChannelCreate"), 2, "archive category and status channel")
}

func TestCommandsReRegisterOnlyWhenTheSetChanges(t *testing.T) {
	ctx := context.Background()
	api := discordapi.NewFake()
	st := store.New(store.NewMemoryHost())
	_, err := Provision(ctx, api, st, input(""))
	require.NoError(t, err)
	in := input("")
	in.CommandsHash = "changed"
	_, err = Provision(ctx, api, st, in)
	require.NoError(t, err)
	assert.Len(t, api.CallsTo("BulkOverwriteGuildCommands"), 2)
}

// An admin's own category whose name happens to be "<base> <year>" is not a
// plugin rollover category: provisioning neither adopts nor re-permissions it.
func TestAdminCategoryNamedLikeARolloverIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	api := discordapi.NewFake()
	st := store.New(store.NewMemoryHost())
	_, err := Provision(ctx, api, st, input(""))
	require.NoError(t, err)
	mine := api.AddChannel(&discordgo.Channel{GuildID: guildID, Name: ArchiveCategoryName + " 2025", Type: discordgo.ChannelTypeGuildCategory})
	api.ResetCalls()
	rec, err := Provision(ctx, api, st, input(""))
	require.NoError(t, err)
	assert.NotContains(t, rec.ArchiveCategoryIDs, mine.ID, "user category adopted as an archive category")
	assert.Empty(t, api.Channels[mine.ID].PermissionOverwrites, "user category re-permissioned: %v", api.Channels[mine.ID].PermissionOverwrites)
}

// effectivePerms applies channel overwrites the way Discord does: @everyone,
// then the member's roles together, then the member.
func effectivePerms(guildID string, base int64, roles []string, userID string, ows []*discordgo.PermissionOverwrite) int64 {
	p := base
	for _, o := range ows {
		if o.ID == guildID && o.Type == discordgo.PermissionOverwriteTypeRole {
			p = (p &^ o.Deny) | o.Allow
		}
	}
	var allow, deny int64
	for _, o := range ows {
		if o.Type == discordgo.PermissionOverwriteTypeRole && slices.Contains(roles, o.ID) {
			allow |= o.Allow
			deny |= o.Deny
		}
	}
	p = (p &^ deny) | allow
	for _, o := range ows {
		if o.ID == userID && o.Type == discordgo.PermissionOverwriteTypeMember {
			p = (p &^ o.Deny) | o.Allow
		}
	}
	return p
}

// Threads are never routed to Kandev and SEND_MESSAGES does not cover them:
// no human role may start or write in threads, and read-only roles may not
// write at all, given Discord's default @everyone permissions.
func TestOverwritesDenyThreadsAndKeepReadOnlyRolesReadOnly(t *testing.T) {
	r := Roles{GuildID: guildID, OperatorRoleID: "300000000000000001", ViewerRoleID: "300000000000000002", BotUserID: "900000000000000001"}
	everyone := discordapi.PermViewChannel | discordapi.PermSendMessages | discordapi.PermAddReactions | discordapi.PermReadMessageHistory |
		discordapi.PermCreatePublicThreads | discordapi.PermCreatePrivateThreads | discordapi.PermSendMessagesInThreads
	threads := discordapi.PermCreatePublicThreads | discordapi.PermCreatePrivateThreads | discordapi.PermSendMessagesInThreads
	for _, tc := range []struct {
		name    string
		role    string
		ows     []*discordgo.PermissionOverwrite
		canSend bool
	}{
		{"operator in a task channel", r.OperatorRoleID, TaskOverwrites(r), true},
		{"viewer in a task channel", r.ViewerRoleID, TaskOverwrites(r), false},
		{"operator in a read-only channel", r.OperatorRoleID, ReadOnlyOverwrites(r), false},
		{"viewer in a read-only channel", r.ViewerRoleID, ReadOnlyOverwrites(r), false},
	} {
		p := effectivePerms(guildID, everyone, []string{tc.role}, "500000000000000001", tc.ows)
		assert.NotZero(t, p&discordapi.PermViewChannel, tc.name)
		assert.Equal(t, tc.canSend, p&discordapi.PermSendMessages != 0, tc.name)
		assert.Zero(t, p&threads, "%s: thread permissions %b", tc.name, p&threads)
	}
	assert.Zero(t, effectivePerms(guildID, everyone, nil, "500000000000000001", TaskOverwrites(r))&discordapi.PermViewChannel, "hidden from @everyone")
}

// Discord omits channels the bot cannot view from the guild listing: a
// hidden #kandev-status or category is kept, not replaced, and one Discord
// confirms deleted is recreated.
func TestHiddenObjectsAreKeptDeletedOnesReplaced(t *testing.T) {
	ctx := context.Background()
	api := discordapi.NewFake()
	st := store.New(store.NewMemoryHost())
	first, err := Provision(ctx, api, st, input(""))
	require.NoError(t, err)
	api.Hidden[first.StatusChannelID] = true
	api.Hidden[first.TaskCategoryIDs[0]] = true
	again, err := Provision(ctx, api, st, input(""))
	require.NoError(t, err)
	assert.Equal(t, first.StatusChannelID, again.StatusChannelID)
	assert.Equal(t, first.TaskCategoryIDs, again.TaskCategoryIDs)

	delete(api.Channels, first.StatusChannelID)
	delete(api.Hidden, first.StatusChannelID)
	replaced, err := Provision(ctx, api, st, input(""))
	require.NoError(t, err)
	assert.NotEqual(t, first.StatusChannelID, replaced.StatusChannelID)
}
