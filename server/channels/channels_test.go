package channels

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"kandev-plugin-discord/server/commands"
	"kandev-plugin-discord/server/config"
	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/provision"
	"kandev-plugin-discord/server/store"
)

const (
	guildID = "223456789012345678"
	appID   = "123456789012345678"
	botID   = "900000000000000001"
)

func TestName(t *testing.T) {
	cases := []struct {
		task pluginsdk.Task
		want string
	}{
		{pluginsdk.Task{Identifier: "KAN-42", Title: "Fix login"}, "kan-42-fix-login"},
		{pluginsdk.Task{Identifier: "KAN-7", Title: "Café: naïve résumé!! 🚀 v2.0"}, "kan-7-cafe-naive-resume-v2-0"},
		{pluginsdk.Task{ID: "0f3e9a2b-1111-2222", Title: "Untitled"}, "task-0f3e9a2b-untitled"},
		{pluginsdk.Task{Identifier: "KAN-1", Title: "   "}, "kan-1"},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, Name(&tc.task))
	}
	long := Name(&pluginsdk.Task{Identifier: "KAN-9", Title: strings.Repeat("word ", 60)})
	assert.LessOrEqual(t, len(long), MaxNameLength)
	assert.False(t, strings.HasSuffix(long, "-"))
}

func TestTopicCarriesParentAndLink(t *testing.T) {
	topic := Topic(&pluginsdk.Task{Identifier: "KAN-2", Title: "Sub"}, "KAN-1", "https://k/t/2")
	assert.Equal(t, "Sub · KAN-2 · subtask of KAN-1 · https://k/t/2", topic)
}

type fixture struct {
	api   *discordapi.Fake
	m     *Manager
	guild store.Guild
	now   time.Time
	notes []string
}

func newFixture(t *testing.T, mutate ...func(*config.Config)) *fixture {
	t.Helper()
	cfg := config.Config{
		ApplicationID: appID, OperatorRoleName: "Kandev Operator", KandevBaseURL: "https://kandev.example.com",
		CloseTrigger: config.CloseOnArchived, ClosedChannelAction: config.ClosedArchive, ArchiveRetentionDays: 30,
	}
	for _, m := range mutate {
		m(&cfg)
	}
	f := &fixture{api: discordapi.NewFake(), now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	g, err := provision.Provision(context.Background(), f.api, store.New(store.NewMemoryHost()), provision.Input{
		Binding: config.Binding{WorkspaceID: "ws", GuildID: guildID}, Config: cfg, BotUserID: botID,
		Commands: commands.Definitions(), CommandsHash: "h",
	})
	require.NoError(t, err)
	f.guild = g
	f.m = &Manager{
		API: f.api, Config: cfg, BotUserID: botID, RetryPoint: f.now.Add(-time.Hour),
		SaveGuild: func(_ context.Context, _ string, g store.Guild) error { f.guild = g; return nil },
		Note:      func(_ context.Context, _ store.Guild, text string) { f.notes = append(f.notes, text) },
	}
	f.api.ResetCalls()
	return f
}

func (f *fixture) sync(t *testing.T, task *pluginsdk.Task, rec store.Channel) Result {
	t.Helper()
	res, err := f.m.Sync(context.Background(), Input{Task: task, Rec: rec, Guild: f.guild, Now: f.now})
	require.NoError(t, err)
	return res
}

func task() *pluginsdk.Task {
	return &pluginsdk.Task{ID: "t1", WorkspaceID: "ws", Identifier: "KAN-42", Title: "Fix login", State: "IN_PROGRESS", CreatedAt: "2026-11-25T11:59:00Z"}
}

func TestCreateOnceWithTopicAndCursors(t *testing.T) {
	f := newFixture(t)
	res := f.sync(t, task(), store.Channel{})
	require.True(t, res.Changed)
	rec := res.Rec
	assert.Equal(t, store.StatusActive, rec.Status)
	ch := f.api.Channels[rec.ChannelID]
	require.NotNil(t, ch)
	assert.Equal(t, "kan-42-fix-login", ch.Name)
	assert.Equal(t, f.guild.TaskCategoryIDs[0], ch.ParentID)
	assert.Contains(t, ch.Topic, "https://kandev.example.com/t/t1")
	assert.Equal(t, rec.ChannelID, rec.InboundCursor)
	assert.Equal(t, "2026-11-25T11:59:00Z", rec.OutboundCursor.CreatedAt)

	f.api.ResetCalls()
	again := f.sync(t, task(), rec)
	assert.False(t, again.Changed)
	assert.Equal(t, 0, f.api.Mutations())
}

func TestOldTaskMirrorsOnlyRecentBacklog(t *testing.T) {
	f := newFixture(t)
	old := task()
	old.CreatedAt = "2026-01-01T00:00:00Z"
	res := f.sync(t, old, store.Channel{})
	assert.Equal(t, f.now.Add(-InitialBacklog).Format(time.RFC3339Nano), res.Rec.OutboundCursor.CreatedAt)
}

func TestCapacityBlockedNotesOnceThenRecovers(t *testing.T) {
	f := newFixture(t)
	full := &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels}
	f.api.FailNext("GuildChannelCreate", full)
	f.api.FailNext("GuildChannelCreate", full)
	res := f.sync(t, task(), store.Channel{})
	assert.Equal(t, store.StatusCapacityBlocked, res.Rec.Status)
	res = f.sync(t, task(), res.Rec)
	assert.Equal(t, store.StatusCapacityBlocked, res.Rec.Status)
	assert.Len(t, f.notes, 1)
	res = f.sync(t, task(), res.Rec)
	assert.Equal(t, store.StatusActive, res.Rec.Status)
}

func TestForbiddenMarksFailedUntilRestart(t *testing.T) {
	f := newFixture(t)
	f.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 403, Code: discordapi.CodeMissingPermissions})
	res := f.sync(t, task(), store.Channel{})
	assert.Equal(t, store.StatusFailed, res.Rec.Status)
	f.api.ResetCalls()
	res = f.sync(t, task(), res.Rec)
	assert.Equal(t, store.StatusFailed, res.Rec.Status)
	assert.Equal(t, 0, f.api.Mutations(), "no retry in the same process")
	f.m.RetryPoint = f.now.Add(time.Minute)
	res = f.sync(t, task(), res.Rec)
	assert.Equal(t, store.StatusActive, res.Rec.Status)
}

func TestCategoryRolloverAtFifty(t *testing.T) {
	f := newFixture(t)
	for range CategoryCapacity {
		f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: f.guild.TaskCategoryIDs[0]})
	}
	res := f.sync(t, task(), store.Channel{})
	require.Len(t, f.guild.TaskCategoryIDs, 2)
	assert.Equal(t, "Kandev Tasks 2", f.api.Channels[f.guild.TaskCategoryIDs[1]].Name)
	assert.Equal(t, f.guild.TaskCategoryIDs[1], f.api.Channels[res.Rec.ChannelID].ParentID)
}

func TestRenameIsDebouncedAndLastTitleWins(t *testing.T) {
	f := newFixture(t)
	rec := f.sync(t, task(), store.Channel{}).Rec

	renamed := task()
	renamed.Title = "Fix login on Safari"
	rec = f.sync(t, renamed, rec).Rec
	assert.Equal(t, "kan-42-fix-login-on-safari", f.api.Channels[rec.ChannelID].Name)

	renamed.Title = "Fix login everywhere"
	f.now = f.now.Add(3 * time.Minute)
	res := f.sync(t, renamed, rec)
	assert.False(t, res.Changed)
	assert.Equal(t, 7*time.Minute, res.RetryAfter)

	renamed.Title = "Fix login for good"
	f.now = f.now.Add(7 * time.Minute)
	rec = f.sync(t, renamed, res.Rec).Rec
	assert.Equal(t, "kan-42-fix-login-for-good", f.api.Channels[rec.ChannelID].Name)
}

func TestArchiveReopenAndRetention(t *testing.T) {
	f := newFixture(t)
	rec := f.sync(t, task(), store.Channel{}).Rec

	archived := task()
	at := "2026-11-25T12:00:00Z"
	archived.ArchivedAt = &at
	rec = f.sync(t, archived, rec).Rec
	assert.Equal(t, store.StatusArchived, rec.Status)
	ch := f.api.Channels[rec.ChannelID]
	assert.Equal(t, f.guild.ArchiveCategoryIDs[0], ch.ParentID)
	assert.True(t, provision.SameOverwrites(ch.PermissionOverwrites, provision.ReadOnlyOverwrites(provision.RolesOf(f.guild, botID))))
	assert.Equal(t, f.now.Add(30*24*time.Hour), rec.DeleteAfter)

	rec = f.sync(t, task(), rec).Rec
	assert.Equal(t, store.StatusActive, rec.Status)
	assert.Equal(t, f.guild.TaskCategoryIDs[0], f.api.Channels[rec.ChannelID].ParentID)
	assert.True(t, rec.DeleteAfter.IsZero())

	rec = f.sync(t, archived, rec).Rec
	f.now = f.now.Add(31 * 24 * time.Hour)
	rec = f.sync(t, archived, rec).Rec
	assert.Equal(t, store.StatusDeleted, rec.Status)
	assert.Nil(t, f.api.Channels[rec.ChannelID])
}

func TestDeleteActionAndTerminalTrigger(t *testing.T) {
	f := newFixture(t, func(c *config.Config) {
		c.ClosedChannelAction = config.ClosedDelete
		c.CloseTrigger = config.CloseOnTerminal
	})
	rec := f.sync(t, task(), store.Channel{}).Rec
	done := task()
	done.State = "COMPLETED"
	rec = f.sync(t, done, rec).Rec
	assert.Equal(t, store.StatusDeleted, rec.Status)
	assert.Nil(t, f.api.Channels[rec.ChannelID])

	rec = f.sync(t, nil, rec).Rec
	assert.Equal(t, store.StatusDeleted, rec.Status, "deleted task stays deleted")
}

func TestManuallyDeletedChannelIsRecreatedWithNote(t *testing.T) {
	f := newFixture(t)
	rec := f.sync(t, task(), store.Channel{}).Rec
	delete(f.api.Channels, rec.ChannelID)
	rec = MarkDeleted(rec, f.now)
	res := f.sync(t, task(), rec)
	assert.Equal(t, store.StatusActive, res.Rec.Status)
	assert.NotEqual(t, rec.ChannelID, res.Rec.ChannelID)
	require.Len(t, f.notes, 1)
	assert.Contains(t, f.notes[0], "Recreated")
}

func archivedTask() *pluginsdk.Task {
	t := task()
	at := "2026-11-25T12:00:00Z"
	t.ArchivedAt = &at
	return t
}

// Saving the settings restarts the plugin with the new retention, which
// applies to channels archived before: 0 keeps them, a lower value frees
// room sooner (the capacity note's advice).
func TestRetentionChangesApplyToArchivedChannels(t *testing.T) {
	f := newFixture(t) // retention 30
	rec := f.sync(t, task(), store.Channel{}).Rec
	rec = f.sync(t, archivedTask(), rec).Rec
	require.Equal(t, store.StatusArchived, rec.Status)

	f.m.Config.ArchiveRetentionDays = 0
	f.now = f.now.Add(31 * 24 * time.Hour)
	res := f.sync(t, archivedTask(), rec)
	assert.Equal(t, store.StatusArchived, res.Rec.Status, "retention 0 keeps the archived channel")
	assert.True(t, res.Changed, "the cleared deadline is saved")
	assert.NotNil(t, f.api.Channels[rec.ChannelID])

	f.m.Config.ArchiveRetentionDays = 1
	rec = f.sync(t, archivedTask(), res.Rec).Rec
	assert.Equal(t, store.StatusDeleted, rec.Status, "a 1-day retention deletes a 31-day-old archive")
	assert.Nil(t, f.api.Channels[rec.ChannelID])
}

// A channel the plugin deleted by policy is recreated without a note that
// claims someone deleted it in Discord.
func TestPolicyDeleteThenReopenIsNotReportedAsDeletedInDiscord(t *testing.T) {
	f := newFixture(t, func(c *config.Config) {
		c.ClosedChannelAction = config.ClosedDelete
		c.CloseTrigger = config.CloseOnTerminal
	})
	rec := f.sync(t, task(), store.Channel{}).Rec
	done := task()
	done.State = "COMPLETED"
	rec = f.sync(t, done, rec).Rec
	require.Equal(t, store.StatusDeleted, rec.Status)
	rec = f.sync(t, task(), rec).Rec
	require.Equal(t, store.StatusActive, rec.Status)
	for _, n := range f.notes {
		assert.NotContains(t, n, "deleted in Discord")
	}
}

// A retention too long for a time.Duration keeps the channel instead of
// wrapping its deadline into the past.
func TestOverlongRetentionNeverDeletes(t *testing.T) {
	f := newFixture(t, func(c *config.Config) { c.ArchiveRetentionDays = 999999 })
	rec := f.sync(t, task(), store.Channel{}).Rec
	rec = f.sync(t, archivedTask(), rec).Rec
	require.Equal(t, store.StatusArchived, rec.Status)
	f.now = f.now.Add(time.Minute)
	rec = f.sync(t, archivedTask(), rec).Rec
	assert.Equal(t, store.StatusArchived, rec.Status)
	assert.NotNil(t, f.api.Channels[rec.ChannelID])
}

// Compatibility characters decompose to uppercase ASCII (™ → TM); names stay
// lowercase, as Discord stores them, so a lost creation is adopted by name.
func TestNameIsLowercaseAndSurvivesDiscordLowercasing(t *testing.T) {
	for _, title := range []string{"Acme™ rollout", "ℍello", "𝐁uild fix"} {
		got := Name(&pluginsdk.Task{Identifier: "KD-1", Title: title})
		assert.Equal(t, strings.ToLower(got), got, title)
	}
	assert.Equal(t, "kd-1-acmetm-rollout", Name(&pluginsdk.Task{Identifier: "KD-1", Title: "Acme™ rollout"}))

	f := newFixture(t)
	f.api.StartIDsAt(f.now)
	tk := task()
	tk.Title = "Acme™ login"
	rec := f.creating(t, tk)
	require.Len(t, f.api.CallsTo("GuildChannelCreate"), 1)
	for _, ch := range f.api.GuildChannelList(guildID) {
		if ch.Type == discordgo.ChannelTypeGuildText {
			ch.Name = strings.ToLower(ch.Name) // what Discord stores
		}
	}
	_, err := f.run(tk, rec)
	require.NoError(t, err)
	assert.Len(t, f.api.CallsTo("GuildChannelCreate"), 1, "the lost creation is adopted, not duplicated")
}

// A category holds 50 channels, one hidden from the bot, so the listing
// shows 49. Discord counts the hidden one and refuses the 51st: creation
// moves on to a rollover category instead of retrying the full one forever.
func TestHiddenChildCountsAgainstCategoryCapacity(t *testing.T) {
	f := newFixture(t)
	full := f.guild.TaskCategoryIDs[0]
	for i := range CategoryCapacity {
		ch := f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: full, Type: discordgo.ChannelTypeGuildText})
		if i == 0 {
			f.api.Hidden[ch.ID] = true
		}
	}
	res, err := f.run(task(), store.Channel{})
	require.NoError(t, err)
	require.Equal(t, store.StatusActive, res.Rec.Status)
	parent := f.api.Channels[res.Rec.ChannelID].ParentID
	assert.NotEqual(t, full, parent, "placed outside the full category")
	assert.Equal(t, provision.TaskCategoryName+" 2", f.api.Channels[parent].Name)
}

func fillWithOneHidden(f *fixture, parent string) {
	for i := range CategoryCapacity {
		ch := f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: parent, Type: discordgo.ChannelTypeGuildText})
		if i == 0 {
			f.api.Hidden[ch.ID] = true
		}
	}
}

// A category Discord refused as full is skipped by later placements, and
// any number of refused categories still leaves room for a rollover.
func TestRefusedCategoriesAreRememberedAndNeverBlockCreation(t *testing.T) {
	f := newFixture(t)
	ids := []string{f.guild.TaskCategoryIDs[0]}
	for range 5 {
		c := f.api.AddChannel(&discordgo.Channel{GuildID: guildID, Name: provision.TaskCategoryName, Type: discordgo.ChannelTypeGuildCategory})
		ids = append(ids, c.ID)
	}
	f.guild.TaskCategoryIDs = ids
	for _, id := range ids {
		fillWithOneHidden(f, id)
	}
	res, err := f.run(task(), store.Channel{})
	require.NoError(t, err)
	require.Equal(t, store.StatusActive, res.Rec.Status)

	f.api.ResetCalls()
	t2 := &pluginsdk.Task{ID: "t2", WorkspaceID: "ws", Identifier: "KAN-43", Title: "Other", State: "IN_PROGRESS"}
	res, err = f.run(t2, store.Channel{})
	require.NoError(t, err)
	require.Equal(t, store.StatusActive, res.Rec.Status)
	assert.Len(t, f.api.CallsTo("GuildChannelCreate"), 1, "no refused call for known-full categories")
}

// At the server's 500-channel limit no archive category can be added: a
// closed task's channel is archived where it is (read-only), with a note.
func TestArchiveAtServerCapacityHappensInPlace(t *testing.T) {
	f := newFixture(t)
	res, err := f.run(task(), store.Channel{})
	require.NoError(t, err)
	for range CategoryCapacity {
		f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: f.guild.ArchiveCategoryIDs[0], Type: discordgo.ChannelTypeGuildText})
	}
	closed := task()
	at := "2026-11-25T12:00:00Z"
	closed.ArchivedAt = &at
	f.now = f.now.Add(time.Minute)
	f.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels})
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	assert.Equal(t, store.StatusArchived, res.Rec.Status)
	ch := f.api.Channels[res.Rec.ChannelID]
	assert.True(t, provision.SameOverwrites(ch.PermissionOverwrites, provision.ReadOnlyOverwrites(provision.RolesOf(f.guild, botID))), "read-only")
	require.Len(t, f.notes, 1)
	assert.Contains(t, f.notes[0], "500 channels")
}

// A channel archived in place at the 500-channel limit moves to the
// archive category once the server has room again.
func TestInPlaceArchiveMovesOnceCapacityFrees(t *testing.T) {
	f := newFixture(t)
	res, err := f.run(task(), store.Channel{})
	require.NoError(t, err)
	archive := f.guild.ArchiveCategoryIDs[0]
	var fillers []string
	for range CategoryCapacity {
		c := f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: archive, Type: discordgo.ChannelTypeGuildText})
		fillers = append(fillers, c.ID)
	}
	closed := task()
	at := "2026-11-25T12:00:00Z"
	closed.ArchivedAt = &at
	f.now = f.now.Add(time.Minute)
	f.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels})
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	require.Equal(t, store.StatusArchived, res.Rec.Status)

	// The admin follows the note and deletes archived channels.
	for _, id := range fillers[:10] {
		delete(f.api.Channels, id)
	}
	rec := res.Rec
	for range 3 {
		f.now = f.now.Add(5 * time.Minute)
		res, err = f.run(closed, rec)
		require.NoError(t, err)
		rec = res.Rec
	}
	assert.Equal(t, archive, f.api.Channels[rec.ChannelID].ParentID, "archived channel still sits in the task category")
}

// Reopening a channel archived in place (already in a task category)
// works at capacity: only its overwrites change.
func TestReopenOfAnInPlaceArchiveNeedsNoCategory(t *testing.T) {
	f := newFixture(t)
	res, err := f.run(task(), store.Channel{})
	require.NoError(t, err)
	tasks := f.guild.TaskCategoryIDs[0]
	for range CategoryCapacity - 1 {
		f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: tasks, Type: discordgo.ChannelTypeGuildText})
	}
	for range CategoryCapacity {
		f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: f.guild.ArchiveCategoryIDs[0], Type: discordgo.ChannelTypeGuildText})
	}
	closed := task()
	at := "2026-11-25T12:00:00Z"
	closed.ArchivedAt = &at
	f.now = f.now.Add(time.Minute)
	f.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels})
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	require.Equal(t, store.StatusArchived, res.Rec.Status)
	require.Equal(t, tasks, f.api.Channels[res.Rec.ChannelID].ParentID)

	// Unarchived while the server is still at 500 channels.
	f.now = f.now.Add(time.Minute)
	f.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels})
	res, err = f.run(task(), res.Rec)
	require.NoError(t, err)
	assert.Equal(t, store.StatusActive, res.Rec.Status, "reopen blocked: %q", res.Rec.LastError)
	ch := f.api.Channels[res.Rec.ChannelID]
	assert.True(t, provision.SameOverwrites(ch.PermissionOverwrites, provision.TaskOverwrites(provision.RolesOf(f.guild, botID))), "still read-only")
}

// An in-place archive whose channel is deleted and later recreated drops
// ArchivedInPlace: a later close at the limit archives the new channel in
// place instead of leaving it active and writable.
func TestArchivedInPlaceDoesNotOutliveItsChannel(t *testing.T) {
	f := newFixture(t)
	res, err := f.run(task(), store.Channel{})
	require.NoError(t, err)
	for range CategoryCapacity {
		f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: f.guild.ArchiveCategoryIDs[0], Type: discordgo.ChannelTypeGuildText})
	}
	closed := task()
	at := "2026-11-25T12:00:00Z"
	closed.ArchivedAt = &at
	f.now = f.now.Add(time.Minute)
	f.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels})
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	require.Equal(t, store.StatusArchived, res.Rec.Status)

	// An admin deletes the read-only channel in Discord (frees room).
	delete(f.api.Channels, res.Rec.ChannelID)
	rec := MarkDeleted(res.Rec, f.now)

	// The task is unarchived: a new channel is created.
	f.now = f.now.Add(time.Minute)
	res, err = f.run(task(), rec)
	require.NoError(t, err)
	require.Equal(t, store.StatusActive, res.Rec.Status)

	// The server is back at 500 channels when the task closes again.
	f.notes = nil
	f.now = f.now.Add(time.Minute)
	f.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels})
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	ch := f.api.Channels[res.Rec.ChannelID]
	assert.Equal(t, store.StatusArchived, res.Rec.Status, "closed task's channel still active")
	assert.True(t, provision.SameOverwrites(ch.PermissionOverwrites, provision.ReadOnlyOverwrites(provision.RolesOf(f.guild, botID))), "closed task's channel still writable")
	assert.Len(t, f.notes, 1, "no in-place note")
}

// Retention deleting an in-place archive drops the flag too.
func TestRetentionClearsArchivedInPlace(t *testing.T) {
	f := newFixture(t)
	res, err := f.run(task(), store.Channel{})
	require.NoError(t, err)
	for range CategoryCapacity {
		f.api.AddChannel(&discordgo.Channel{GuildID: guildID, ParentID: f.guild.ArchiveCategoryIDs[0], Type: discordgo.ChannelTypeGuildText})
	}
	closed := task()
	at := "2026-11-25T12:00:00Z"
	closed.ArchivedAt = &at
	f.now = f.now.Add(time.Minute)
	f.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels})
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	require.Equal(t, store.StatusArchived, res.Rec.Status)
	f.now = f.now.Add(31 * 24 * time.Hour)
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	require.Equal(t, store.StatusDeleted, res.Rec.Status)
	assert.False(t, res.Rec.ArchivedInPlace, "deleted record keeps ArchivedInPlace")
}

// A reopen blocked at the 500-channel limit is noted; once the task closes
// again, a later blocked reopen is noted again.
func TestEachBlockedReopenIsNoted(t *testing.T) {
	f := newFixture(t)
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

	// Reopened at the limit: blocked, announced.
	f.now = f.now.Add(time.Minute)
	f.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels})
	res, err = f.run(task(), res.Rec)
	require.NoError(t, err)
	require.Equal(t, store.StatusArchived, res.Rec.Status)
	require.Len(t, f.notes, 1)

	// Closed again; days later reopened, still at the limit.
	f.now = f.now.Add(time.Minute)
	res, err = f.run(closed, res.Rec)
	require.NoError(t, err)
	f.now = f.now.Add(72 * time.Hour)
	f.api.FailNext("GuildChannelCreate", &discordapi.Error{Status: 400, Code: discordapi.CodeMaxGuildChannels})
	res, err = f.run(task(), res.Rec)
	require.NoError(t, err)
	require.Equal(t, store.StatusArchived, res.Rec.Status)
	assert.Len(t, f.notes, 2, "the second blocked reopen is not announced")
}
