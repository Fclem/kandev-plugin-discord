package channels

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

// An in-place archive at the 500-channel limit pays one refused
// rollover create per reconcile (plan.md accepted risk), not two.
func TestInPlaceArchiveRetryCost(t *testing.T) {
	f := newFixture(t)
	f.m.SaveRecord = func(context.Context, store.Channel) error { return nil }
	res, err := f.run(task(), store.Channel{})
	require.NoError(t, err)
	for range CategoryCapacity {
		f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: f.guild.ArchiveCategoryIDs[0], Type: discordgo.ChannelTypeGuildText})
	}
	closed := task()
	at := "2026-11-25T12:00:00Z"
	closed.ArchivedAt = &at
	full := &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels}
	f.now = f.now.Add(time.Minute)
	f.api.FailNext("GuildChannelCreate", full)
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	require.True(t, res.Rec.ArchivedInPlace)

	// Next reconcile, still at 500 channels.
	f.api.ResetCalls()
	f.now = f.now.Add(5 * time.Minute)
	f.api.FailNext("GuildChannelCreate", full)
	f.api.FailNext("GuildChannelCreate", full)
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	assert.Len(t, f.api.CallsTo("GuildChannels"), 1, "listings per reconcile")
	assert.Len(t, f.api.CallsTo("GuildChannelCreate"), 1, "refused rollover creates per reconcile")
}
