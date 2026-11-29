// Package provision prepares a bound guild: operator and viewer roles, the
// task and archive categories with their permission overwrites, the
// #kandev-status channel, and the guild commands. It reuses what it created
// before, so a second run creates nothing.
package provision

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"kandev-plugin-discord/server/config"
	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/store"
)

// Object names.
const (
	TaskCategoryName    = "Kandev Tasks"
	ArchiveCategoryName = "Kandev Archive"
	StatusChannelName   = "kandev-status"
)

// Overwrite bit sets. Threads are never routed to Kandev, and Discord's
// SEND_MESSAGES does not cover them, so every human role is denied thread
// creation and thread posting; read-only roles are denied sending too.
const (
	botAllow = discordapi.PermViewChannel | discordapi.PermSendMessages | discordapi.PermReadMessageHistory |
		discordapi.PermEmbedLinks | discordapi.PermAddReactions | discordapi.PermPinMessages
	readAllow  = discordapi.PermViewChannel | discordapi.PermReadMessageHistory
	writeAllow = readAllow | discordapi.PermSendMessages | discordapi.PermAddReactions
	threadDeny = discordapi.PermCreatePublicThreads | discordapi.PermCreatePrivateThreads | discordapi.PermSendMessagesInThreads
	writeDeny  = discordapi.PermSendMessages | discordapi.PermAddReactions | threadDeny
)

// OverwritesVersion changes whenever the overwrite bit sets above change,
// so existing task channels rewrite their overwrites (channels.RolesKey).
const OverwritesVersion = "2"

// Roles identifies the IDs an overwrite set refers to.
type Roles struct {
	GuildID, OperatorRoleID, ViewerRoleID, BotUserID string
}

// RolesOf returns the overwrite inputs for a provisioned guild.
func RolesOf(g store.Guild, botUserID string) Roles {
	return Roles{GuildID: g.GuildID, OperatorRoleID: g.OperatorRoleID, ViewerRoleID: g.ViewerRoleID, BotUserID: botUserID}
}

// TaskOverwrites: hidden from @everyone; operators read and write (no
// threads); viewers read; the bot has what it needs.
func TaskOverwrites(r Roles) []*discordgo.PermissionOverwrite {
	return overwrites(r, writeAllow, threadDeny)
}

// ReadOnlyOverwrites is TaskOverwrites with sending denied to operators,
// for archived channels and #kandev-status.
func ReadOnlyOverwrites(r Roles) []*discordgo.PermissionOverwrite {
	return overwrites(r, readAllow, writeDeny)
}

func overwrites(r Roles, operatorAllow, operatorDeny int64) []*discordgo.PermissionOverwrite {
	out := []*discordgo.PermissionOverwrite{
		{ID: r.GuildID, Type: discordgo.PermissionOverwriteTypeRole, Deny: discordapi.PermViewChannel},
		{ID: r.BotUserID, Type: discordgo.PermissionOverwriteTypeMember, Allow: botAllow},
	}
	if r.OperatorRoleID != "" {
		out = append(out, &discordgo.PermissionOverwrite{ID: r.OperatorRoleID, Type: discordgo.PermissionOverwriteTypeRole, Allow: operatorAllow, Deny: operatorDeny})
	}
	if r.ViewerRoleID != "" {
		out = append(out, &discordgo.PermissionOverwrite{ID: r.ViewerRoleID, Type: discordgo.PermissionOverwriteTypeRole, Allow: readAllow, Deny: writeDeny})
	}
	return out
}

// SameOverwrites compares overwrite sets regardless of order.
func SameOverwrites(a, b []*discordgo.PermissionOverwrite) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		if !slices.ContainsFunc(b, func(y *discordgo.PermissionOverwrite) bool {
			return x.ID == y.ID && x.Type == y.Type && x.Allow == y.Allow && x.Deny == y.Deny
		}) {
			return false
		}
	}
	return true
}

// Input is one provisioning run.
type Input struct {
	Binding      config.Binding
	Config       config.Config
	BotUserID    string
	Commands     []*discordgo.ApplicationCommand
	CommandsHash string
	Now          time.Time
	// RegisterCommands registers the commands even when the stored hash
	// matches: the bot left the server, and Discord removed them.
	RegisterCommands bool
	// SaveRoles publishes a role change (store and caller state) before the
	// later steps; nil stores the record.
	SaveRoles func(ctx context.Context, rec store.Guild) error
}

// Provision creates or reuses every guild object and stores the record.
// A change of operator or viewer role is published through SaveRoles as
// soon as the roles are resolved, so a failure in a later step still moves
// authority: task channels converge on the new roles (their RolesKey no
// longer matches) and nothing is posted under the former ones.
func Provision(ctx context.Context, api discordapi.API, st *store.Store, in Input) (store.Guild, error) {
	rec, _, err := st.Guild(ctx, in.Binding.WorkspaceID)
	if err != nil {
		return rec, err
	}
	if rec.GuildID != in.Binding.GuildID {
		rec = store.Guild{GuildID: in.Binding.GuildID}
	}
	prev := rec
	roles, err := api.GuildRoles(ctx, rec.GuildID)
	if err != nil {
		return rec, fmt.Errorf("listing roles: %w", err)
	}
	if rec.OperatorRoleID, err = ensureRole(ctx, api, rec.GuildID, roles, prev.OperatorRoleID, in.Config.OperatorRoleName); err != nil {
		return prev, err
	}
	rec.ViewerRoleID = ""
	if in.Config.ViewerRoleName != "" {
		if rec.ViewerRoleID, err = ensureRole(ctx, api, rec.GuildID, roles, prev.ViewerRoleID, in.Config.ViewerRoleName); err != nil {
			return prev, err
		}
	}
	if rec.OperatorRoleID != prev.OperatorRoleID || rec.ViewerRoleID != prev.ViewerRoleID {
		save := in.SaveRoles
		if save == nil {
			save = func(ctx context.Context, rec store.Guild) error { return st.PutGuild(ctx, in.Binding.WorkspaceID, rec) }
		}
		if err := save(ctx, rec); err != nil {
			return prev, fmt.Errorf("saving roles: %w", err)
		}
	}

	channels, err := api.GuildChannels(ctx, rec.GuildID)
	if err != nil {
		return rec, fmt.Errorf("listing channels: %w", err)
	}
	r := RolesOf(rec, in.BotUserID)
	if rec.TaskCategoryIDs, err = ensureCategories(ctx, api, rec.GuildID, channels, rec.TaskCategoryIDs, TaskCategoryName, TaskOverwrites(r)); err != nil {
		return rec, err
	}
	if rec.ArchiveCategoryIDs, err = ensureCategories(ctx, api, rec.GuildID, channels, rec.ArchiveCategoryIDs, ArchiveCategoryName, ReadOnlyOverwrites(r)); err != nil {
		return rec, err
	}
	if rec.StatusChannelID, err = ensureStatusChannel(ctx, api, rec.GuildID, channels, rec.StatusChannelID, ReadOnlyOverwrites(r)); err != nil {
		return rec, err
	}

	if rec.CommandsHash != in.CommandsHash || in.RegisterCommands {
		if err := api.BulkOverwriteGuildCommands(ctx, in.Config.ApplicationID, rec.GuildID, in.Commands); err != nil {
			return rec, fmt.Errorf("registering commands: %w", err)
		}
		rec.CommandsHash = in.CommandsHash
	}
	if rec.ProvisionedAt.IsZero() {
		rec.ProvisionedAt = in.Now
	}
	return rec, st.PutGuild(ctx, in.Binding.WorkspaceID, rec)
}

// ensureRole returns the role with the configured name: the stored one
// while its name still matches the setting, otherwise one found by name or
// created. Changing the setting therefore moves authority to the new role;
// task channels converge their overwrites through their RolesKey.
func ensureRole(ctx context.Context, api discordapi.API, guildID string, roles []*discordgo.Role, storedID, name string) (string, error) {
	for _, r := range roles {
		if r.ID == storedID && r.Name == name {
			return r.ID, nil
		}
	}
	for _, r := range roles {
		if r.Name == name {
			return r.ID, nil
		}
	}
	no := false
	perms := int64(0)
	created, err := api.GuildRoleCreate(ctx, guildID, &discordgo.RoleParams{Name: name, Mentionable: &no, Hoist: &no, Permissions: &perms})
	if err != nil {
		return "", fmt.Errorf("creating role %q: %w", name, err)
	}
	return created.ID, nil
}

// ensureCategories keeps the stored categories that still exist, or finds
// or creates the first one, and corrects their overwrites. A stored
// category missing from the listing is kept unless Discord confirms it is
// gone (the listing omits categories the bot cannot view). Rollover
// categories ("<name> 2", …) the record lacks (their record write failed)
// are adopted by name, so they are neither forgotten nor created twice.
func ensureCategories(ctx context.Context, api discordapi.API, guildID string, channels []*discordgo.Channel, stored []string, name string, want []*discordgo.PermissionOverwrite) ([]string, error) {
	var kept []string
	keep := func(ch *discordgo.Channel) error {
		if err := fixOverwrites(ctx, api, ch, want); err != nil {
			return err
		}
		kept = append(kept, ch.ID)
		return nil
	}
	isCategory := func(c *discordgo.Channel) bool { return c.Type == discordgo.ChannelTypeGuildCategory }
	for _, id := range stored {
		ch := find(channels, func(c *discordgo.Channel) bool { return c.ID == id && isCategory(c) })
		if ch == nil {
			exists, err := Unlisted(ctx, api, id)
			if err != nil {
				return nil, err
			}
			if exists {
				kept = append(kept, id)
			}
			continue
		}
		if err := keep(ch); err != nil {
			return nil, err
		}
	}
	if len(kept) == 0 {
		if ch := find(channels, func(c *discordgo.Channel) bool { return c.Name == name && isCategory(c) }); ch != nil {
			if err := keep(ch); err != nil {
				return nil, err
			}
		}
	}
	for _, ch := range channels {
		if isCategory(ch) && isRollover(ch.Name, name) && madeHere(ch, want) && !slices.Contains(kept, ch.ID) {
			if err := keep(ch); err != nil {
				return nil, err
			}
		}
	}
	if len(kept) > 0 {
		return kept, nil
	}
	ch, err := CreateCategory(ctx, api, guildID, name, want)
	if err != nil {
		return nil, err
	}
	return []string{ch.ID}, nil
}

// isRollover reports a rollover category name: base, a space, and a
// number from 2.
func isRollover(name, base string) bool {
	rest, ok := strings.CutPrefix(name, base+" ")
	n, err := strconv.Atoi(rest)
	return ok && err == nil && n >= 2 && strconv.Itoa(n) == rest
}

// madeHere reports a category this plugin created: it carries the bot's
// member overwrite, which an admin's own category of the same name does not.
func madeHere(ch *discordgo.Channel, want []*discordgo.PermissionOverwrite) bool {
	for _, w := range want {
		if w.Type != discordgo.PermissionOverwriteTypeMember {
			continue
		}
		for _, o := range ch.PermissionOverwrites {
			if o.Type == w.Type && o.ID == w.ID && o.Allow == w.Allow {
				return true
			}
		}
	}
	return false
}

// CreateCategory creates one category with overwrites.
func CreateCategory(ctx context.Context, api discordapi.API, guildID, name string, want []*discordgo.PermissionOverwrite) (*discordgo.Channel, error) {
	ch, err := api.GuildChannelCreate(ctx, guildID, discordgo.GuildChannelCreateData{
		Name: name, Type: discordgo.ChannelTypeGuildCategory, PermissionOverwrites: want,
	})
	if err != nil {
		return nil, fmt.Errorf("creating category %q: %w", name, err)
	}
	return ch, nil
}

func ensureStatusChannel(ctx context.Context, api discordapi.API, guildID string, channels []*discordgo.Channel, storedID string, want []*discordgo.PermissionOverwrite) (string, error) {
	ch := find(channels, func(c *discordgo.Channel) bool { return storedID != "" && c.ID == storedID })
	if ch == nil && storedID != "" {
		// Missing from the listing: hidden from the bot, or deleted.
		exists, err := Unlisted(ctx, api, storedID)
		if err != nil || exists {
			return storedID, err
		}
	}
	if ch == nil {
		ch = find(channels, func(c *discordgo.Channel) bool {
			return c.Name == StatusChannelName && c.Type == discordgo.ChannelTypeGuildText
		})
	}
	if ch != nil {
		return ch.ID, fixOverwrites(ctx, api, ch, want)
	}
	created, err := api.GuildChannelCreate(ctx, guildID, discordgo.GuildChannelCreateData{
		Name: StatusChannelName, Type: discordgo.ChannelTypeGuildText, PermissionOverwrites: want,
		Topic: "Kandev Discord bridge status: connections, provisioning, and capacity.",
	})
	if err != nil {
		return "", fmt.Errorf("creating #%s: %w", StatusChannelName, err)
	}
	return created.ID, nil
}

// Unlisted reports whether a stored channel or category missing from the
// guild listing still exists: Discord omits the ones the bot cannot view,
// so only a confirmed 404 means it is gone. Another error is returned.
func Unlisted(ctx context.Context, api discordapi.API, id string) (exists bool, err error) {
	gone, err := discordapi.Probe(ctx, api, id)
	switch {
	case gone:
		return false, nil
	case err == nil || discordapi.IsForbidden(err):
		return true, nil
	}
	return false, fmt.Errorf("reading channel %s: %w", id, err)
}

func fixOverwrites(ctx context.Context, api discordapi.API, ch *discordgo.Channel, want []*discordgo.PermissionOverwrite) error {
	if SameOverwrites(ch.PermissionOverwrites, want) {
		return nil
	}
	if _, err := api.ChannelEdit(ctx, ch.ID, &discordgo.ChannelEdit{PermissionOverwrites: want}); err != nil {
		return fmt.Errorf("updating permissions of %q: %w", ch.Name, err)
	}
	return nil
}

func find(channels []*discordgo.Channel, match func(*discordgo.Channel) bool) *discordgo.Channel {
	for _, c := range channels {
		if match(c) {
			return c
		}
	}
	return nil
}
