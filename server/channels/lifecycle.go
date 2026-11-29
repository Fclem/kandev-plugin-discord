package channels

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/kdlbs/kandev/pluginsdk"

	"kandev-plugin-discord/server/config"
	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/provision"
	"kandev-plugin-discord/server/store"
)

// Limits and timings.
const (
	CategoryCapacity = 50
	RenameInterval   = 10 * time.Minute
	// InitialBacklog bounds how much existing conversation a new channel
	// mirrors: messages since the task's creation, but at most this old.
	InitialBacklog = 10 * time.Minute
)

// Manager applies the channel state machine for one task at a time.
type Manager struct {
	API       discordapi.API
	Config    config.Config
	BotUserID string
	// RetryPoint is when `failed` creations are tried again: the bridge
	// passes the workspace's last successful provisioning (or the process
	// start), after which the cause (missing permissions, the bot out of
	// the server) may be gone.
	RetryPoint time.Time
	// CategoryLock serializes category selection, rollover, and the channel
	// placement that counts against it, across every task of the process.
	CategoryLock *sync.Mutex
	// Refusals are the categories Discord refused as full, shared across
	// placements under CategoryLock; nil keeps them for this Manager only.
	Refusals CategoryRefusals
	// CurrentGuild returns the latest guild record (after other tasks'
	// rollovers); nil means use Input.Guild.
	CurrentGuild func(workspaceID string) (store.Guild, bool)
	// SaveGuild persists a guild record after category rollover.
	SaveGuild func(ctx context.Context, workspaceID string, g store.Guild) error
	// SaveIntent persists the record before a channel is created, so a lost
	// write after creation is recovered by adopting the channel on retry.
	SaveIntent func(ctx context.Context, rec store.Channel) error
	// SaveRecord persists the record before a move, with its overwrites
	// marked unknown (RolesKey ""): if the write after the move is lost,
	// the next Converge rewrites them for the recorded status.
	SaveRecord func(ctx context.Context, rec store.Channel) error
	// Owner returns the task a channel is routed to, if any; adoption never
	// takes another task's channel.
	Owner func(ctx context.Context, channelID string) (taskID string, found bool, err error)
	// Note posts one line to the guild's #kandev-status.
	Note func(ctx context.Context, g store.Guild, text string)
}

// Input is one task's observed state.
type Input struct {
	// Task is nil when Kandev no longer has the task.
	Task             *pluginsdk.Task
	Rec              store.Channel
	Guild            store.Guild
	ParentIdentifier string
	// ParentUnknown means the parent task could not be read: the topic is
	// left alone rather than rewritten without its "subtask of" part.
	ParentUnknown bool
	Now           time.Time
}

// Result is the new record and when to look again.
type Result struct {
	Rec        store.Channel
	Changed    bool
	RetryAfter time.Duration
}

// WantOpen reports whether a task should have an open channel.
func WantOpen(cfg config.Config, task *pluginsdk.Task) bool {
	if task == nil || task.ArchivedAt != nil || (task.IsEphemeral && !cfg.IncludeEphemeralTasks) {
		return false
	}
	if cfg.CloseTrigger == config.CloseOnTerminal && (task.State == "COMPLETED" || task.State == "CANCELLED") {
		return false
	}
	return true
}

// Sync moves the record one step toward the desired state.
func (m *Manager) Sync(ctx context.Context, in Input) (Result, error) {
	rec := in.Rec
	want := WantOpen(m.Config, in.Task)
	switch rec.Status {
	case "", store.StatusDeleted, store.StatusCapacityBlocked, store.StatusCreating:
		if !want {
			if rec.Status == store.StatusCreating && rec.Creation != nil {
				return m.abandon(ctx, in)
			}
			if rec.Status == store.StatusCapacityBlocked {
				// The task closed while blocked: a later reopen blocked
				// again is noted again.
				rec.Status, rec.LastError, rec.UpdatedAt = store.StatusDeleted, "", in.Now
				return Result{Rec: rec, Changed: true}, nil
			}
			return Result{Rec: rec}, nil
		}
		return m.create(ctx, in)
	case store.StatusFailed:
		// A failed record with a channel is a channel the bot lost access
		// to: the bridge decides when to try it again (Reactivate). One
		// without a channel is a failed creation, retried after RetryPoint.
		if rec.ChannelID != "" || !want || !rec.UpdatedAt.Before(m.RetryPoint) {
			return Result{Rec: rec}, nil
		}
		return m.create(ctx, in)
	case store.StatusActive:
		if !want {
			return m.close(ctx, in)
		}
		res, err := m.converge(ctx, in, false)
		if err != nil || res.Rec.Status != store.StatusActive {
			return res, err
		}
		next, err := m.rename(ctx, Input{Task: in.Task, Rec: res.Rec, Guild: in.Guild, ParentIdentifier: in.ParentIdentifier, ParentUnknown: in.ParentUnknown, Now: in.Now})
		next.Changed = next.Changed || res.Changed
		return next, err
	case store.StatusArchived:
		if want {
			if !rec.AccessLostAt.IsZero() && !rec.UpdatedAt.Before(m.RetryPoint) {
				// The bot lost access to it: retried at the next retry
				// point, not on every task event.
				return Result{Rec: rec}, nil
			}
			return m.reopen(ctx, in)
		}
		// The deadline follows the current retention setting, so changing
		// it (0 keeps) applies to channels archived before the change.
		retimed := false
		if d := m.deleteAfter(rec.ClosedAt); !rec.ClosedAt.IsZero() && !d.Equal(rec.DeleteAfter) {
			rec.DeleteAfter, retimed = d, true
			in.Rec = rec
		}
		if rec.LastError == atCapacity {
			// A reopen blocked at capacity is over: the task closed again.
			rec.LastError, retimed = "", true
			in.Rec = rec
		}
		if !rec.DeleteAfter.IsZero() && !in.Now.Before(rec.DeleteAfter) {
			return m.remove(ctx, in, "retention period ended")
		}
		if rec.ArchivedInPlace {
			// Archived where it was at the channel limit: move it to the
			// archive once there is room.
			moved, err := m.move(ctx, in, true)
			if err != nil || moved.Rec.Status != store.StatusArchived {
				return moved, err
			}
			in.Rec, rec = moved.Rec, moved.Rec
			retimed = retimed || moved.Changed
		}
		res, err := m.converge(ctx, in, true)
		res.Changed = res.Changed || retimed
		if err != nil || res.Rec.Status != store.StatusArchived {
			return res, err
		}
		if !rec.DeleteAfter.IsZero() {
			res.RetryAfter = rec.DeleteAfter.Sub(in.Now)
		}
		return res, nil
	}
	return Result{Rec: rec}, nil
}

// deleteAfter is when a channel archived at closedAt is deleted under the
// current retention setting; zero keeps it. config.Parse bounds the
// setting; a retention too long for a time.Duration keeps the channel
// rather than wrapping the deadline into the past.
func (m *Manager) deleteAfter(closedAt time.Time) time.Time {
	const day = 24 * time.Hour
	if days := m.Config.ArchiveRetentionDays; days > 0 && int64(days) <= int64(math.MaxInt64/day) {
		return closedAt.Add(time.Duration(days) * day)
	}
	return time.Time{}
}

// abandon settles a creation whose task closed (or vanished) before its
// record was written: a channel Discord made for it is adopted, and the
// adoption is saved before anything else, so the next sync closes it like
// any other channel (archived or deleted) and a failure while closing is
// recovered from the record. No unrouted channel stays writable.
func (m *Manager) abandon(ctx context.Context, in Input) (Result, error) {
	rec := in.Rec
	var ch *discordgo.Channel
	err := m.place(ctx, in, func(p *placement) error {
		var err error
		ch, err = p.adoptable(ctx, *rec.Creation, rec.TaskID)
		return err
	})
	if err != nil {
		return Result{Rec: rec}, fmt.Errorf("looking for an unrecorded channel: %w", err)
	}
	made := *rec.Creation
	rec.Creation, rec.UpdatedAt, rec.LastError = nil, in.Now, ""
	if ch == nil {
		rec.Status = store.StatusDeleted // nothing was created
		return Result{Rec: rec, Changed: true}, nil
	}
	rec.ChannelID, rec.Status, rec.RolesKey = ch.ID, store.StatusActive, made.RolesKey
	rec.SyncedTitle, rec.SyncedTopic = made.Title, made.Topic
	if rec.OutboundCursor.CreatedAt == "" {
		// Nothing was ever mirrored there; the close posts nothing old.
		rec.OutboundCursor = store.Cursor{CreatedAt: in.Now.UTC().Format(time.RFC3339Nano)}
	}
	return Result{Rec: rec, Changed: true, RetryAfter: time.Second}, nil
}

// deletedInDiscord marks a record whose channel Discord deleted, as
// opposed to one the plugin deleted (closed_channel_action, retention).
const deletedInDiscord = "channel was deleted in Discord"

// atCapacity is the record error at Discord's 500-channel server limit.
const atCapacity = "the server reached Discord's 500-channel limit"

// MarkDeleted records that Discord deleted the channel. Its access state
// goes with it: a recreated channel starts fresh.
func MarkDeleted(rec store.Channel, now time.Time) store.Channel {
	rec.Status = store.StatusDeleted
	rec.LastError = deletedInDiscord
	rec.UpdatedAt, rec.AccessLostAt, rec.ArchivedInPlace, rec.MoveUnconfirmed = now, time.Time{}, false, false
	return rec
}

func (m *Manager) roles(g store.Guild) provision.Roles { return provision.RolesOf(g, m.BotUserID) }

// RolesKey identifies the role set and overwrite version a channel's
// overwrites were written for; a change of either makes Converge rewrite
// them.
func RolesKey(g store.Guild) string {
	return "v" + provision.OverwritesVersion + ":" + g.OperatorRoleID + "/" + g.ViewerRoleID
}

func (m *Manager) topic(in Input) string {
	return Topic(in.Task, in.ParentIdentifier, m.Config.TaskURL(in.Task.ID))
}

// converge is Converge for Sync: a record whose overwrites are unknown
// (RolesKey "": a move whose record write may have been lost, or a
// reactivated channel) or whose last move is unconfirmed (a later Converge
// may have restored RolesKey) may also sit in the wrong category, so it is
// moved for its status (only its overwrites change when the category is
// right).
func (m *Manager) converge(ctx context.Context, in Input, readOnly bool) (Result, error) {
	if in.Rec.RolesKey == "" || in.Rec.MoveUnconfirmed {
		return m.move(ctx, in, readOnly)
	}
	return m.Converge(ctx, in, readOnly)
}

// Converge rewrites a channel's overwrites after the operator or viewer
// role changed, so a former operator role loses access. Nothing may be
// posted to an active channel until its RolesKey matches the guild's.
func (m *Manager) Converge(ctx context.Context, in Input, readOnly bool) (Result, error) {
	rec := in.Rec
	key := RolesKey(in.Guild)
	if rec.RolesKey == key {
		return Result{Rec: rec}, nil
	}
	overwrites := provision.TaskOverwrites(m.roles(in.Guild))
	if readOnly {
		overwrites = provision.ReadOnlyOverwrites(m.roles(in.Guild))
	}
	if _, err := m.API.ChannelEdit(ctx, rec.ChannelID, &discordgo.ChannelEdit{PermissionOverwrites: overwrites}); err != nil {
		if discordapi.IsGone(err) {
			return Result{Rec: MarkDeleted(rec, in.Now), Changed: true}, nil
		}
		return Result{Rec: rec}, fmt.Errorf("updating channel permissions: %w", err)
	}
	rec.RolesKey, rec.UpdatedAt = key, in.Now
	if readOnly {
		rec.AccessLostAt = time.Time{} // reached: an archived record tracks no outage
	}
	return Result{Rec: rec, Changed: true}, nil
}

// placement holds the category lock while a channel is created or moved.
type placement struct {
	m        *Manager
	guild    store.Guild
	channels []*discordgo.Channel
	now      time.Time
}

// refusal is a category Discord refused as full while the listing showed
// listed children: the listing omits children the bot cannot see, which
// Discord counts.
type refusal struct {
	listed int
	at     time.Time
}

// CategoryRefusals remembers refused categories across placements; the
// caller keeps one per process and guards it with the category lock.
type CategoryRefusals map[string]refusal

// refusalTTL bounds how long a refused category is skipped while its
// listing is unchanged (a hidden child may have been deleted meanwhile).
const refusalTTL = time.Hour

// refused reports a category Discord recently refused as full, unless its
// listing has fewer children since.
func (p *placement) refused(id string, listed int) bool {
	r, ok := p.m.Refusals[id]
	if ok && (listed < r.listed || p.now.Sub(r.at) >= refusalTTL) {
		delete(p.m.Refusals, id)
		return false
	}
	return ok
}

// tryParents runs op on a category with room, moving on to the next one
// (or a new rollover category) while Discord answers that it is full. The
// refusal is remembered across placements, so later ones skip the
// category instead of paying the refused call again.
func (p *placement) tryParents(ctx context.Context, workspaceID string, archive bool, op func(parent string) error) error {
	if p.m.Refusals == nil {
		p.m.Refusals = CategoryRefusals{}
	}
	// Every stored category can be refused once, then a rollover is made.
	for range len(p.guild.TaskCategoryIDs) + len(p.guild.ArchiveCategoryIDs) + 2 {
		parent, err := p.categoryWithRoom(ctx, workspaceID, archive)
		if err != nil {
			return err
		}
		listed := p.listed(parent)
		if err := op(parent); !discordapi.IsParentFull(err) || p.refused(parent, listed) {
			return err
		}
		p.m.Refusals[parent] = refusal{listed: listed, at: p.now}
	}
	return errors.New("every category Discord offered was full")
}

// listed counts a category's children in the listing.
func (p *placement) listed(id string) int {
	n := 0
	for _, c := range p.channels {
		if c.ParentID == id {
			n++
		}
	}
	return n
}

// place locks category selection, refreshes the guild record, lists the
// guild's channels, and runs fn. fn's channel creation or move happens
// under the lock, so concurrent tasks see each other's placements.
func (m *Manager) place(ctx context.Context, in Input, fn func(p *placement) error) error {
	if m.CategoryLock != nil {
		m.CategoryLock.Lock()
		defer m.CategoryLock.Unlock()
	}
	g := in.Guild
	if m.CurrentGuild != nil {
		if cur, ok := m.CurrentGuild(workspaceOf(in)); ok && cur.GuildID == g.GuildID {
			g = cur
		}
	}
	channels, err := m.API.GuildChannels(ctx, g.GuildID)
	if err != nil {
		return fmt.Errorf("listing channels: %w", err)
	}
	return fn(&placement{m: m, guild: g, channels: channels, now: in.Now})
}

func workspaceOf(in Input) string {
	if in.Task != nil {
		return in.Task.WorkspaceID
	}
	return in.Rec.WorkspaceID
}

// create makes the task's channel. Before asking Discord it saves the
// record as `creating` with what it asks for (name, topic, time), so a
// retry after a lost record write adopts the channel Discord made, even if
// the task was renamed meanwhile, instead of creating a duplicate.
func (m *Manager) create(ctx context.Context, in Input) (Result, error) {
	prev := in.Rec
	rec := prev
	rec.TaskID, rec.WorkspaceID, rec.GuildID = in.Task.ID, in.Task.WorkspaceID, in.Guild.GuildID
	rec.UpdatedAt = in.Now
	want := store.Creation{Name: Name(in.Task), Topic: m.topic(in), Title: in.Task.Title, At: in.Now}
	var (
		ch   *discordgo.Channel
		made store.Creation
	)
	err := m.place(ctx, in, func(p *placement) error {
		if prev.Status == store.StatusCreating && prev.Creation != nil {
			found, err := p.adoptable(ctx, *prev.Creation, in.Task.ID)
			if err != nil || found != nil {
				ch, made = found, *prev.Creation
				return err
			}
		}
		return p.tryParents(ctx, workspaceOf(in), false, func(parent string) error {
			want.RolesKey = RolesKey(p.guild)
			if m.SaveIntent != nil {
				intent := rec
				// No channel yet: a former (deleted) channel must not be routed.
				intent.ChannelID, intent.Status, intent.Creation = "", store.StatusCreating, &want
				if err := m.SaveIntent(ctx, intent); err != nil {
					return fmt.Errorf("saving creation intent: %w", err)
				}
			}
			var err error
			ch, err = m.API.GuildChannelCreate(ctx, p.guild.GuildID, discordgo.GuildChannelCreateData{
				Name: want.Name, Type: discordgo.ChannelTypeGuildText, Topic: want.Topic,
				ParentID: parent, PermissionOverwrites: provision.TaskOverwrites(m.roles(p.guild)),
			})
			made = want
			return err
		})
	})
	if err == nil {
		rec.ChannelID, rec.Status, rec.LastError, rec.Creation, rec.AccessLostAt = ch.ID, store.StatusActive, "", nil, time.Time{}
		// An adopted channel carries the name, topic, and overwrites of the
		// original request: rename converges the name, and a RolesKey that
		// is not the guild's makes Converge rewrite the overwrites before
		// anything is posted.
		rec.SyncedTitle, rec.SyncedTopic, rec.LastRenamedAt = made.Title, made.Topic, time.Time{}
		rec.RolesKey = made.RolesKey
		rec.InboundCursor, rec.InboundInflight = ch.ID, ""
		rec.CardMessageID, rec.CardHash, rec.CardPinned = "", "", false
		rec.ClosedAt, rec.DeleteAfter, rec.ArchivedInPlace, rec.MoveUnconfirmed = time.Time{}, time.Time{}, false, false
		if prev.OutboundCursor.CreatedAt == "" {
			rec.OutboundCursor = store.Cursor{CreatedAt: initialCursor(in.Task, in.Now)}
		}
		if prev.Status == store.StatusDeleted && prev.LastError == deletedInDiscord && m.Note != nil {
			m.Note(ctx, in.Guild, fmt.Sprintf("Recreated the channel of %s (#%s) after it was deleted in Discord.", label(in.Task), ch.Name))
		}
		res := Result{Rec: rec, Changed: true}
		if made.Title != in.Task.Title || made.RolesKey != RolesKey(in.Guild) {
			res.RetryAfter = time.Second // converge the adopted channel promptly
		}
		return res, nil
	}
	// The outcomes below are definite: nothing was created, and a former
	// (deleted) channel ID must not stay routed. A failed record with a
	// channel ID therefore always means a channel the bot lost access to.
	rec.Creation, rec.ChannelID = nil, ""
	switch {
	case discordapi.HasCode(err, discordapi.CodeMaxGuildChannels):
		rec.Status, rec.LastError = store.StatusCapacityBlocked, atCapacity
		if prev.Status != store.StatusCapacityBlocked && m.Note != nil {
			m.Note(ctx, in.Guild, fmt.Sprintf("Cannot create a channel for %s: the server has 500 channels. Delete archived channels or lower the archive retention; the plugin retries every 5 minutes.", label(in.Task)))
		}
		return Result{Rec: rec, Changed: true}, nil
	case discordapi.IsForbidden(err) || discordapi.Status(err) == 404:
		rec.Status, rec.LastError = store.StatusFailed, err.Error()
		if prev.Status != store.StatusFailed && m.Note != nil {
			m.Note(ctx, in.Guild, fmt.Sprintf("Cannot create a channel for %s: %v. Check the bot's permissions in this server; the plugin retries every 5 minutes.", label(in.Task), err))
		}
		return Result{Rec: rec, Changed: true}, nil
	}
	// Unknown outcome: the saved intent (if any) lets the retry adopt.
	return Result{Rec: prev}, fmt.Errorf("creating channel: %w", err)
}

// adoptSkew tolerates clock skew between this host and Discord's IDs.
const adoptSkew = time.Minute

// adoptable finds the channel an earlier attempt asked Discord for: a text
// channel in a plugin task category with the requested name and topic,
// created after the request, and not routed to another task.
func (p *placement) adoptable(ctx context.Context, c store.Creation, taskID string) (*discordgo.Channel, error) {
	for _, ch := range p.channels {
		if ch.Type != discordgo.ChannelTypeGuildText || ch.Name != c.Name || strings.TrimSpace(ch.Topic) != strings.TrimSpace(c.Topic) {
			continue
		}
		if !slices.Contains(p.guild.TaskCategoryIDs, ch.ParentID) {
			continue
		}
		if created, err := discordgo.SnowflakeTimestamp(ch.ID); err != nil || created.Before(c.At.Add(-adoptSkew)) {
			continue
		}
		if p.m.Owner != nil {
			owner, found, err := p.m.Owner(ctx, ch.ID)
			if err != nil {
				return nil, fmt.Errorf("checking channel ownership: %w", err)
			}
			if found && owner != taskID {
				continue
			}
		}
		return ch, nil
	}
	return nil, nil
}

func initialCursor(task *pluginsdk.Task, now time.Time) string {
	floor := now.Add(-InitialBacklog).UTC()
	created, err := time.Parse(time.RFC3339Nano, task.CreatedAt)
	if err != nil || created.Before(floor) {
		return floor.Format(time.RFC3339Nano)
	}
	return task.CreatedAt
}

func (m *Manager) rename(ctx context.Context, in Input) (Result, error) {
	rec := in.Rec
	topic := m.topic(in)
	if in.ParentUnknown || (in.Task.Title == rec.SyncedTitle && topic == rec.SyncedTopic) {
		return Result{Rec: rec}, nil
	}
	if wait := RenameInterval - in.Now.Sub(rec.LastRenamedAt); !rec.LastRenamedAt.IsZero() && wait > 0 {
		return Result{Rec: rec, RetryAfter: wait}, nil
	}
	edit := &discordgo.ChannelEdit{Topic: topic}
	if in.Task.Title != rec.SyncedTitle {
		edit.Name = Name(in.Task)
	}
	if _, err := m.API.ChannelEdit(ctx, rec.ChannelID, edit); err != nil {
		if discordapi.IsGone(err) {
			return Result{Rec: MarkDeleted(rec, in.Now), Changed: true}, nil
		}
		return Result{Rec: rec}, fmt.Errorf("renaming channel: %w", err)
	}
	rec.SyncedTitle, rec.SyncedTopic, rec.LastRenamedAt, rec.UpdatedAt = in.Task.Title, topic, in.Now, in.Now
	return Result{Rec: rec, Changed: true}, nil
}

func (m *Manager) close(ctx context.Context, in Input) (Result, error) {
	if m.Config.ClosedChannelAction == config.ClosedDelete {
		return m.remove(ctx, in, "task closed")
	}
	return m.move(ctx, in, true)
}

func (m *Manager) reopen(ctx context.Context, in Input) (Result, error) {
	return m.move(ctx, in, false)
}

// move archives (read-only, archive category) or reopens a channel. A
// channel already in a destination category only has its overwrites
// changed: no category is needed, even at the server's channel limit. One
// missing from the listing (hidden from the bot, or deleted) is left to
// its edit's answer (403 or 404) rather than placed anew.
func (m *Manager) move(ctx context.Context, in Input, archive bool) (Result, error) {
	rec := in.Rec
	target := store.StatusActive
	if archive {
		target = store.StatusArchived
	}
	inPlace := false
	err := m.place(ctx, in, func(p *placement) error {
		var listed *discordgo.Channel
		for _, c := range p.channels {
			if c.ID == rec.ChannelID {
				listed = c
				break
			}
		}
		// Reopening: the inbound cursor jumps to the channel's newest
		// message, read from Discord before the channel turns writable, so
		// messages posted while it was archived are skipped and every later
		// one is delivered whatever the clocks say. A retry of a reopen that
		// may have applied (MoveUnconfirmed) keeps the boundary saved first.
		if !archive && rec.Status != store.StatusActive && !rec.MoveUnconfirmed && listed != nil && listed.LastMessageID != "" &&
			(rec.InboundCursor == "" || discordapi.CompareIDs(listed.LastMessageID, rec.InboundCursor) > 0) {
			rec.InboundCursor, rec.InboundInflight = listed.LastMessageID, ""
		}
		// Changing between writable and read-only: a lost record write
		// after the edit must make the next sync rewrite the overwrites.
		// Skipped only while the stored record is already an unconfirmed,
		// unknown-overwrites intent (a converge since may have set RolesKey).
		if m.SaveRecord != nil && rec.Status != target && (rec.RolesKey != "" || !rec.MoveUnconfirmed) {
			pending := rec
			pending.RolesKey, pending.MoveUnconfirmed = "", true
			if err := m.SaveRecord(ctx, pending); err != nil {
				return fmt.Errorf("saving move intent: %w", err)
			}
			rec.RolesKey, rec.MoveUnconfirmed = "", true
		}
		overwrites := provision.TaskOverwrites(m.roles(p.guild))
		dest := p.guild.TaskCategoryIDs
		if archive {
			overwrites, dest = provision.ReadOnlyOverwrites(m.roles(p.guild)), p.guild.ArchiveCategoryIDs
		}
		if listed == nil || (listed.ParentID != "" && slices.Contains(dest, listed.ParentID)) {
			_, err := m.API.ChannelEdit(ctx, rec.ChannelID, &discordgo.ChannelEdit{PermissionOverwrites: overwrites})
			return err
		}
		return p.tryParents(ctx, workspaceOf(in), archive, func(parent string) error {
			_, err := m.API.ChannelEdit(ctx, rec.ChannelID, &discordgo.ChannelEdit{ParentID: parent, PermissionOverwrites: overwrites})
			return err
		})
	})
	if discordapi.HasCode(err, discordapi.CodeMaxGuildChannels) {
		// No category can be added at the server's 500-channel limit, so
		// nothing moved in Discord: the record keeps its overwrites key,
		// and the overwrites converge where the channel is.
		rec.RolesKey, rec.MoveUnconfirmed = in.Rec.RolesKey, false
		stay := func() (Result, error) {
			res, err := m.Converge(ctx, Input{Task: in.Task, Rec: rec, Guild: in.Guild, Now: in.Now}, rec.Status == store.StatusArchived)
			res.Changed = true
			return res, err
		}
		switch {
		case !archive && rec.Status == store.StatusActive:
			return stay() // open, writable where it is
		case !archive:
			if rec.LastError != atCapacity && m.Note != nil {
				m.Note(ctx, in.Guild, fmt.Sprintf("Cannot reopen the channel of %s: the server has 500 channels. Delete archived channels or lower the archive retention; the plugin retries every 5 minutes.", label(in.Task)))
			}
			rec.LastError, rec.UpdatedAt = atCapacity, in.Now
			return stay()
		case rec.ArchivedInPlace && rec.Status == store.StatusArchived:
			return stay() // still no room: stays where it is
		}
		// Archive in place: read-only where it is, so the closed task's
		// channel stops taking messages; moved once there is room.
		_, err = m.API.ChannelEdit(ctx, rec.ChannelID, &discordgo.ChannelEdit{PermissionOverwrites: provision.ReadOnlyOverwrites(m.roles(in.Guild))})
		if err == nil {
			inPlace = true
			if m.Note != nil {
				m.Note(ctx, in.Guild, fmt.Sprintf("Archived the channel of %s where it is: the server has 500 channels, so no archive category can be added. It moves to the archive once there is room.", label(in.Task)))
			}
		}
	}
	if err != nil {
		if discordapi.IsGone(err) {
			return Result{Rec: MarkDeleted(rec, in.Now), Changed: true}, nil
		}
		if !archive && discordapi.IsForbidden(err) && rec.Status == store.StatusArchived {
			// The bot cannot reach the archived channel to reopen it:
			// lost access, noted once and retried at the next retry point.
			if rec.AccessLostAt.IsZero() {
				rec.AccessLostAt = in.Now
				if m.Note != nil {
					m.Note(ctx, in.Guild, fmt.Sprintf("⚠️ The bot lost access to <#%s>, so the channel of %s cannot be reopened. Restore the bot's permissions there; the plugin retries every 5 minutes.", rec.ChannelID, label(in.Task)))
				}
			}
			// This attempt changed nothing; an earlier unconfirmed one may
			// have applied, so its flag (and boundary) stays.
			rec.LastError, rec.UpdatedAt, rec.MoveUnconfirmed = "the bot lost access to the channel: "+err.Error(), in.Now, in.Rec.MoveUnconfirmed
			return Result{Rec: rec, Changed: true}, nil
		}
		verb := "reopening"
		if archive {
			verb = "archiving"
		}
		return Result{Rec: rec}, fmt.Errorf("%s channel: %w", verb, err)
	}
	rec.RolesKey, rec.UpdatedAt, rec.CloseRequestedAt = RolesKey(in.Guild), in.Now, time.Time{}
	rec.LastError, rec.ArchivedInPlace, rec.MoveUnconfirmed = "", inPlace, false
	if archive {
		// An archived record tracks no outage: the reopen probes access
		// again. A reopen keeps AccessLostAt (an active record's recovery
		// is announced once mirroring works).
		rec.AccessLostAt = time.Time{}
	}
	if !archive {
		rec.Status, rec.ClosedAt, rec.DeleteAfter = store.StatusActive, time.Time{}, time.Time{}
		if in.Rec.Status != store.StatusActive {
			rec.Opens++ // prompts closed on archive are posted again under new nonces
		}
		return Result{Rec: rec, Changed: true}, nil
	}
	if rec.Status != store.StatusArchived {
		rec.Status, rec.ClosedAt, rec.DeleteAfter = store.StatusArchived, in.Now, m.deleteAfter(in.Now)
	}
	return Result{Rec: rec, Changed: true}, nil
}

func (m *Manager) remove(ctx context.Context, in Input, why string) (Result, error) {
	rec := in.Rec
	if err := m.API.ChannelDelete(ctx, rec.ChannelID); err != nil && !discordapi.IsGone(err) {
		return Result{Rec: rec}, fmt.Errorf("deleting channel (%s): %w", why, err)
	}
	rec.Status, rec.UpdatedAt, rec.LastError, rec.AccessLostAt = store.StatusDeleted, in.Now, "", time.Time{}
	rec.ArchivedInPlace, rec.MoveUnconfirmed = false, false
	return Result{Rec: rec, Changed: true}, nil
}

// categoryWithRoom returns a task (or archive) category with fewer than 50
// channels, creating the next one ("Kandev Tasks 2", …) when all are full.
// Categories deleted in Discord are dropped from the record first, so
// creation never targets a parent that no longer exists. The caller holds
// the category lock.
func (p *placement) categoryWithRoom(ctx context.Context, workspaceID string, archive bool) (string, error) {
	m, g := p.m, p.guild
	ids, base, overwrites := g.TaskCategoryIDs, provision.TaskCategoryName, provision.TaskOverwrites(m.roles(g))
	if archive {
		ids, base, overwrites = g.ArchiveCategoryIDs, provision.ArchiveCategoryName, provision.ReadOnlyOverwrites(m.roles(g))
	}
	counts := map[string]int{}
	isCategory := map[string]bool{}
	for _, c := range p.channels {
		counts[c.ParentID]++
		if c.Type == discordgo.ChannelTypeGuildCategory {
			isCategory[c.ID] = true
		}
	}
	// A stored category missing from the listing is dropped only once
	// Discord confirms it is gone; one hidden from the bot stays recorded
	// but takes no channels.
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		if isCategory[id] {
			kept = append(kept, id)
			continue
		}
		exists, err := provision.Unlisted(ctx, m.API, id)
		if err != nil {
			return "", err
		}
		if exists {
			kept = append(kept, id)
		}
	}
	for _, id := range kept {
		if isCategory[id] && counts[id] < CategoryCapacity && !p.refused(id, counts[id]) {
			if len(kept) == len(ids) {
				return id, nil
			}
			return id, p.saveCategories(ctx, workspaceID, archive, kept)
		}
	}
	name := base
	if len(kept) > 0 {
		name = fmt.Sprintf("%s %d", base, len(kept)+1)
	}
	ch, err := provision.CreateCategory(ctx, m.API, g.GuildID, name, overwrites)
	if err != nil {
		return "", err
	}
	return ch.ID, p.saveCategories(ctx, workspaceID, archive, append(kept, ch.ID))
}

// saveCategories stores a new task (or archive) category list.
func (p *placement) saveCategories(ctx context.Context, workspaceID string, archive bool, ids []string) error {
	g := p.guild
	if archive {
		g.ArchiveCategoryIDs = ids
	} else {
		g.TaskCategoryIDs = ids
	}
	p.guild = g
	if p.m.SaveGuild == nil {
		return nil
	}
	return p.m.SaveGuild(ctx, workspaceID, g)
}

func label(t *pluginsdk.Task) string {
	if t == nil {
		return "a task deleted in Kandev"
	}
	if t.Identifier != "" {
		return t.Identifier + " " + fmt.Sprintf("%q", t.Title)
	}
	return fmt.Sprintf("%q", t.Title)
}
