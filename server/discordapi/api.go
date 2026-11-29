// Package discordapi is the plugin's only boundary to Discord's REST API.
// API is the narrow interface the rest of the plugin depends on; Client
// implements it with bwmarrin/discordgo and Fake records calls for tests.
//
// Implementations never log or return the bot token.
package discordapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// API is every Discord REST call the plugin makes.
type API interface {
	CurrentUser(ctx context.Context) (*discordgo.User, error)
	CurrentApplication(ctx context.Context) (*discordgo.Application, error)
	CurrentUserGuilds(ctx context.Context) ([]*discordgo.UserGuild, error)

	// GuildMember returns a member with roles (REST; no privileged intent).
	GuildMember(ctx context.Context, guildID, userID string) (*discordgo.Member, error)
	GuildRoles(ctx context.Context, guildID string) ([]*discordgo.Role, error)
	GuildRoleCreate(ctx context.Context, guildID string, params *discordgo.RoleParams) (*discordgo.Role, error)
	// GuildChannels lists the channels the bot can view: since channel
	// obfuscation, Discord omits the others, so a channel missing from the
	// listing is not necessarily deleted (see Probe).
	GuildChannels(ctx context.Context, guildID string) ([]*discordgo.Channel, error)
	// Channel reads one channel: 404 when it is gone, 403 when the bot
	// cannot view it.
	Channel(ctx context.Context, channelID string) (*discordgo.Channel, error)
	GuildChannelCreate(ctx context.Context, guildID string, data discordgo.GuildChannelCreateData) (*discordgo.Channel, error)
	ChannelEdit(ctx context.Context, channelID string, data *discordgo.ChannelEdit) (*discordgo.Channel, error)
	ChannelDelete(ctx context.Context, channelID string) error

	// ChannelMessages returns up to limit messages newer than afterID, in
	// the order Discord returns them (newest first).
	ChannelMessages(ctx context.Context, channelID string, limit int, afterID string) ([]*discordgo.Message, error)
	MessageSend(ctx context.Context, channelID string, data *discordgo.MessageSend) (*discordgo.Message, error)
	// MessageSendOnce posts with an enforced nonce: within Discord's nonce
	// window (a few minutes), a repeated send with the same nonce returns
	// the first message instead of posting again. nonce is at most 25
	// characters.
	MessageSendOnce(ctx context.Context, channelID string, data *discordgo.MessageSend, nonce string) (*discordgo.Message, error)
	MessageEdit(ctx context.Context, data *discordgo.MessageEdit) (*discordgo.Message, error)
	ReactionAdd(ctx context.Context, channelID, messageID, emoji string) error
	MessagePin(ctx context.Context, channelID, messageID string) error

	BulkOverwriteGuildCommands(ctx context.Context, appID, guildID string, commands []*discordgo.ApplicationCommand) error
	InteractionRespond(ctx context.Context, interaction *discordgo.Interaction, resp *discordgo.InteractionResponse) error
	InteractionEdit(ctx context.Context, interaction *discordgo.Interaction, edit *discordgo.WebhookEdit) error
}

// Discord JSON error codes the plugin branches on.
const (
	CodeUnknownChannel          = 10003
	CodeUnknownMessage          = 10008
	CodeUnknownInteraction      = 10062
	CodeMaxGuildChannels        = 30013
	CodeMissingAccess           = 50001
	CodeMissingPermissions      = 50013
	CodeMaxPinsReached          = 30003
	CodeInteractionAcknowledged = 40060
)

// ErrHalted is returned for every bot call after Discord rejected the token
// with HTTP 401, until the plugin restarts with new settings.
var ErrHalted = errors.New("discord calls are halted: the bot token was rejected (HTTP 401)")

// Error is a sanitized non-2xx Discord response.
type Error struct {
	Status  int
	Code    int
	Message string
	// FormCodes are the field error codes of an Invalid Form Body (50035)
	// response, such as CHANNEL_PARENT_MAX_CHANNELS.
	FormCodes []string
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("discord API returned HTTP %d", e.Status)
	if e.Code != 0 {
		msg += fmt.Sprintf(" (code %d)", e.Code)
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	if len(e.FormCodes) > 0 {
		msg += " (" + strings.Join(e.FormCodes, ", ") + ")"
	}
	return msg
}

// formParentFull is Discord's field error for a category that already has
// its maximum of 50 channels.
const formParentFull = "CHANNEL_PARENT_MAX_CHANNELS"

// IsParentFull reports a create or move rejected because the category is
// full. Discord counts every child, including channels the bot cannot see
// (which the guild listing omits).
func IsParentFull(err error) bool {
	var e *Error
	return errors.As(err, &e) && slices.Contains(e.FormCodes, formParentFull)
}

// Status returns the HTTP status of a Discord error, or 0.
func Status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// HasCode reports whether err is a Discord error with the JSON code.
func HasCode(err error, code int) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// IsGone reports whether the target channel or message no longer exists or
// is no longer reachable by the bot.
func IsGone(err error) bool {
	return Status(err) == http.StatusNotFound || HasCode(err, CodeUnknownChannel) || HasCode(err, CodeUnknownMessage)
}

// IsForbidden reports a 403 (missing access or permissions).
func IsForbidden(err error) bool { return Status(err) == http.StatusForbidden }

// SnowflakeAt is the smallest snowflake ID Discord could assign at t; every
// message posted before t has a smaller ID.
func SnowflakeAt(t time.Time) string {
	return strconv.FormatUint(uint64(t.UnixMilli()-discordEpochMs)<<22, 10)
}

// Probe tells apart a channel missing from GuildChannels: gone when Discord
// confirms it no longer exists; otherwise err is the read's error (a 403
// when the bot cannot view it), or nil when it exists.
func Probe(ctx context.Context, api API, channelID string) (gone bool, err error) {
	_, err = api.Channel(ctx, channelID)
	if IsGone(err) {
		return true, nil
	}
	return false, err
}

// NoMentions is the allowed-mentions value every bot message uses, so agent
// text can never ping @everyone, roles, or users.
func NoMentions() *discordgo.MessageAllowedMentions {
	return &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
}

// Nonce derives a message nonce (24 hex characters, under Discord's 25)
// from the parts identifying one logical post.
func Nonce(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:12])
}
