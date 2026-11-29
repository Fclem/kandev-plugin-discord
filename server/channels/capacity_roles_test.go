package channels

import (
	"context"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/provision"
	"kandev-plugin-discord/server/store"
)

// A role change reaches a channel archived in place at the 500-channel
// limit, so the former operator role loses access to it.
func TestRoleChangeReachesAnInPlaceArchive(t *testing.T) {
	f := newFixture(t)
	f.m.SaveRecord = func(_ context.Context, rec store.Channel) error { return nil }
	res, err := f.run(task(), store.Channel{})
	require.NoError(t, err)
	for range CategoryCapacity {
		f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: f.guild.ArchiveCategoryIDs[0], Type: discordgo.ChannelTypeGuildText})
	}
	closed := task()
	at := "2026-11-25T12:00:00Z"
	closed.ArchivedAt = &at
	full := &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels}
	for range 10 {
		f.api.FailNext("GuildChannelCreate", full)
	}
	f.now = f.now.Add(time.Minute)
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	require.True(t, res.Rec.ArchivedInPlace)
	// One reconcile while still at the limit.
	f.now = f.now.Add(5 * time.Minute)
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)

	// The operator role changes (re-provisioning published new roles).
	f.guild.OperatorRoleID = "777777777777777777"
	for range 3 {
		f.now = f.now.Add(5 * time.Minute)
		res, err = f.run(closed, res.Rec)
		require.NoError(t, err)
	}
	ch := f.api.Channels[res.Rec.ChannelID]
	assert.True(t, provision.SameOverwrites(ch.PermissionOverwrites, provision.ReadOnlyOverwrites(provision.RolesOf(f.guild, botID))),
		"in-place archive still carries the former roles' overwrites; record RolesKey=%q", res.Rec.RolesKey)
}

// A role change reaches an archived channel whose reopen is blocked at the
// 500-channel limit.
func TestRoleChangeReachesABlockedReopen(t *testing.T) {
	f := newFixture(t)
	f.m.SaveRecord = func(_ context.Context, rec store.Channel) error { return nil }
	res, err := f.run(task(), store.Channel{})
	require.NoError(t, err)
	closed := task()
	at := "2026-11-25T12:00:00Z"
	closed.ArchivedAt = &at
	f.now = f.now.Add(time.Minute)
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	require.Equal(t, store.StatusArchived, res.Rec.Status)
	for range CategoryCapacity {
		f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: f.guild.TaskCategoryIDs[0], Type: discordgo.ChannelTypeGuildText})
	}
	full := &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels}
	for range 10 {
		f.api.FailNext("GuildChannelCreate", full)
	}
	f.now = f.now.Add(time.Minute)
	res, err = f.run(task(), res.Rec)
	require.NoError(t, err)
	require.Equal(t, store.StatusArchived, res.Rec.Status, "reopen blocked")
	f.guild.OperatorRoleID = "777777777777777777"
	for range 3 {
		f.now = f.now.Add(5 * time.Minute)
		res, err = f.run(task(), res.Rec)
		require.NoError(t, err)
	}
	ch := f.api.Channels[res.Rec.ChannelID]
	assert.True(t, provision.SameOverwrites(ch.PermissionOverwrites, provision.ReadOnlyOverwrites(provision.RolesOf(f.guild, botID))),
		"blocked reopen still carries the former roles' overwrites; record RolesKey=%q", res.Rec.RolesKey)
}
