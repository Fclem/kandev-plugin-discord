// Package bridge wires Kandev events, the Discord gateway, and the feature
// packages together. Every piece of work for one task runs on that task's
// scheduler queue.
package bridge

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"kandev-plugin-discord/server/channels"
	"kandev-plugin-discord/server/commands"
	"kandev-plugin-discord/server/config"
	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/gateway"
	"kandev-plugin-discord/server/kandev"
	"kandev-plugin-discord/server/provision"
	"kandev-plugin-discord/server/store"
)

// Deps are the bridge's collaborators.
type Deps struct {
	// Context is what every job runs with; cancel it to stop the bridge.
	Context context.Context
	Config  config.Config
	API     discordapi.API
	Host    kandev.Host
	Store   *store.Store
	// Halted reports a REST 401; nil means never.
	Halted func() bool
	// HaltNotifier, when set, wakes the gateway on the first REST 401.
	HaltNotifier interface{ OnHalt(func()) }
	Now          func() time.Time
}

// Bridge is the running plugin.
type Bridge struct {
	cfg          config.Config
	api          discordapi.API
	host         kandev.Host
	st           *store.Store
	halted       func() bool
	haltNotifier interface{ OnHalt(func()) }
	now          func() time.Time
	// started is the process start, after which `failed` channels retry.
	started time.Time

	ctx    context.Context
	sched  *Scheduler
	timers timers
	events *lru
	// categoryMu serializes category selection and rollover (channels).
	categoryMu sync.Mutex
	// authority fences posting against role changes: every post to a task
	// channel (from its RolesKey check on) holds it for reading, and a role
	// change is published under it for writing, so no post that starts
	// after a role change can use the former role's overwrites.
	authority sync.RWMutex

	mu           sync.Mutex
	botUserID    string
	guilds       map[string]store.Guild // workspace → provisioned record
	health       store.Health
	syncing      map[string]bool      // task → sync queued
	queueCounts  map[string]int       // session → queued messages
	sessionTasks map[string]string    // session → task
	steps        map[string]stepCache // workflow → step names
	// readyGen counts READY events; caughtUp records, per channel, the
	// generation whose missed messages were delivered, or a unique
	// negative mark (markCatchUp) when the channel must catch up again.
	readyGen     int
	caughtUp     map[string]int
	catchUpMarks int
	// notices is the lifecycle notice state per guild (notices.go).
	notices map[string]*guildNotices
	// provisionedAt is each workspace's last successful provisioning; it
	// is a retry point for channels the bot lost access to.
	provisionedAt   map[string]time.Time
	downNoticeDelay time.Duration
	// departures counts, per bound guild, the times the bot was seen out
	// of it (absent from READY, or GUILD_DELETE) since its last successful
	// provisioning. Discord dropped the guild's commands, so the next
	// provisioning registers them again, and a pass that a departure
	// overtook does not end the hold.
	departures map[string]int
	// refusals are categories Discord refused as full (guarded by
	// categoryMu, see channels.Manager.Refusals).
	refusals channels.CategoryRefusals
}

// New returns an idle bridge; Run starts the gateway. The scheduler exists
// from construction, so events may be handled before Run.
func New(d Deps) *Bridge {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Halted == nil {
		d.Halted = func() bool { return false }
	}
	if d.Context == nil {
		d.Context = context.Background()
	}
	b := &Bridge{
		cfg: d.Config, api: d.API, host: d.Host, st: d.Store, halted: d.Halted, haltNotifier: d.HaltNotifier,
		now: d.Now, started: d.Now(), ctx: d.Context, sched: NewScheduler(d.Context),
		events:        newLRU(4096),
		guilds:        map[string]store.Guild{},
		syncing:       map[string]bool{},
		caughtUp:      map[string]int{},
		notices:       map[string]*guildNotices{},
		provisionedAt: map[string]time.Time{},
		departures:    map[string]int{},
		refusals:      channels.CategoryRefusals{},
		// A routine reconnect takes seconds; only a longer outage is noted.
		downNoticeDelay: time.Minute,
	}
	b.health = store.Health{GatewayState: gateway.StateStopped}
	for _, binding := range d.Config.Bindings {
		b.health.Bindings = append(b.health.Bindings, store.BindingHealth{WorkspaceID: binding.WorkspaceID, GuildID: binding.GuildID})
	}
	return b
}

// Run connects the gateway, with a fresh session from newSession for each
// connection attempt, and blocks until the bridge context ends or the
// gateway stops for good.
func (b *Bridge) Run(newSession func() *discordgo.Session) gateway.State {
	ctx := b.ctx
	sup := &gateway.Supervisor{
		Budget: &gateway.StoreBudget{St: b.st},
		Halted: b.halted,
		Report: func(s gateway.State) { b.setGateway(ctx, s) },
	}
	sup.Dial = func() gateway.Conn {
		sess := newSession()
		gateway.Observe(sess, sup)
		sess.ShouldReconnectOnError = false
		sess.StateEnabled = false
		sess.Identify.Intents = gateway.Intents
		// Handlers run on the gateway goroutine in event order and only
		// queue work, so per-channel message order survives into the task
		// queue.
		sess.SyncEvents = true
		sess.AddHandler(func(_ *discordgo.Session, r *discordgo.Ready) { b.onReady(ctx, r) })
		sess.AddHandler(func(_ *discordgo.Session, g *discordgo.GuildCreate) { b.onGuildCreate(ctx, g.Guild) })
		sess.AddHandler(func(_ *discordgo.Session, c *discordgo.ChannelDelete) { b.onChannelDelete(ctx, c.Channel) })
		sess.AddHandler(func(_ *discordgo.Session, g *discordgo.GuildDelete) { b.onGuildDelete(ctx, g.Guild) })
		sess.AddHandler(func(_ *discordgo.Session, c *discordgo.ChannelUpdate) { b.onChannelUpdate(c.Channel) })
		sess.AddHandler(func(_ *discordgo.Session, m *discordgo.MessageCreate) { b.onMessageCreate(ctx, m) })
		sess.AddHandler(func(_ *discordgo.Session, i *discordgo.InteractionCreate) { go b.onInteraction(ctx, i) })
		sess.AddHandler(func(_ *discordgo.Session, _ *discordgo.Disconnect) { sup.Disconnected() })
		return gateway.NewSession(sess)
	}
	if b.haltNotifier != nil {
		b.haltNotifier.OnHalt(sup.Halt)
	}
	go b.reconcileLoop(ctx)
	final := sup.Run(ctx)
	b.timers.stopAll()
	return final
}

// onReady records the bot identity before any GUILD_CREATE is handled and
// reports bound guilds the bot is not a member of. Provisioning follows
// each GUILD_CREATE.
func (b *Bridge) onReady(ctx context.Context, r *discordgo.Ready) {
	member := map[string]bool{}
	for _, g := range r.Guilds {
		member[g.ID] = true
	}
	b.mu.Lock()
	if r.User != nil {
		b.botUserID = r.User.ID
	}
	b.readyGen++
	b.mu.Unlock()
	for _, binding := range b.cfg.Bindings {
		if member[binding.GuildID] {
			b.setMember(binding.GuildID, true)
		} else {
			b.leftGuild(binding)
		}
	}
	b.saveHealth(ctx)
}

// onGuildCreate provisions a bound guild, then reconciles its workspace:
// Discord does not replay events missed while the bridge was offline. A
// guild the bot rejoined (re-invited) has its channels caught up, like
// after a READY: messages posted meanwhile were never delivered live.
func (b *Bridge) onGuildCreate(ctx context.Context, g *discordgo.Guild) {
	binding, ok := b.cfg.BindingForGuild(g.ID)
	if !ok || g.Unavailable {
		return
	}
	b.mu.Lock()
	if b.departures[g.ID] > 0 {
		b.readyGen++
	}
	b.mu.Unlock()
	b.setMember(g.ID, true)
	b.saveHealth(ctx)
	b.sched.Do("guild:"+g.ID, func(ctx context.Context) { b.provisionAndReconcile(ctx, binding) })
}

// onGuildDelete notes that the bot left (was kicked from) a bound guild;
// an outage (Unavailable) is not a departure.
func (b *Bridge) onGuildDelete(ctx context.Context, g *discordgo.Guild) {
	binding, ok := b.cfg.BindingForGuild(g.ID)
	if !ok || g.Unavailable {
		return
	}
	b.leftGuild(binding)
	b.saveHealth(ctx)
}

// setMember records whether the bot is in a bound guild, with an invite
// link when it is not.
func (b *Bridge) setMember(guildID string, member bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.health.Bindings {
		bh := &b.health.Bindings[i]
		if bh.GuildID != guildID {
			continue
		}
		bh.BotMember, bh.InviteURL = member, ""
		if !member {
			bh.InviteURL = discordapi.InviteURL(b.cfg.ApplicationID, bh.GuildID)
			log.Printf("discord: bot is not a member of server %s bound to workspace %s; invite it: %s", bh.GuildID, bh.WorkspaceID, bh.InviteURL)
		}
	}
}

// leftGuild handles a bound guild the bot is not in. The workspace is held
// (nothing is posted or provisioned until a GUILD_CREATE), and the guild's
// commands, which Discord removed with the bot, are registered again at the
// next provisioning: in memory now, and durably by forgetting the stored
// commands hash.
func (b *Bridge) leftGuild(binding config.Binding) {
	b.setMember(binding.GuildID, false)
	b.mu.Lock()
	b.departures[binding.GuildID]++
	delete(b.guilds, binding.WorkspaceID)
	b.mu.Unlock()
	b.sched.Do("guild:"+binding.GuildID, func(ctx context.Context) {
		b.categoryMu.Lock()
		defer b.categoryMu.Unlock()
		rec, found, err := b.st.Guild(ctx, binding.WorkspaceID)
		if err != nil || !found || rec.GuildID != binding.GuildID || rec.CommandsHash == "" {
			return
		}
		rec.CommandsHash = ""
		if err := b.st.PutGuild(ctx, binding.WorkspaceID, rec); err != nil {
			log.Printf("discord: server %s: forgetting its commands: %v", binding.GuildID, err)
		}
	})
}

// provisionAndReconcile provisions a guild and reconciles its workspace. A
// failed re-provisioning of a known guild still reconciles with the record
// it has.
func (b *Bridge) provisionAndReconcile(ctx context.Context, binding config.Binding) {
	_, known := b.guild(binding.WorkspaceID)
	if b.provisionGuild(ctx, binding) || known {
		b.reconcileWorkspace(ctx, binding)
	}
}

// provisionGuild needs the bot's user ID for its channel overwrites; a
// failed attempt is retried by the periodic reconcile. It holds the
// category lock: channel placement rewrites the same guild record (category
// rollover), and neither may overwrite the other's update.
func (b *Bridge) provisionGuild(ctx context.Context, binding config.Binding) bool {
	botID := b.botID()
	var (
		rec store.Guild
		err error
	)
	b.categoryMu.Lock()
	_, known := b.guild(binding.WorkspaceID)
	b.mu.Lock()
	departures := b.departures[binding.GuildID]
	b.mu.Unlock()
	if botID == "" {
		err = errors.New("the bot identity is not known yet (no READY)")
	} else {
		rec, err = provision.Provision(ctx, b.api, b.st, provision.Input{
			Binding: binding, Config: b.cfg, BotUserID: botID,
			Commands: commands.Definitions(), CommandsHash: commands.DefinitionsHash(b.cfg.ApplicationID), Now: b.now(),
			RegisterCommands: departures > 0,
			SaveRoles:        func(ctx context.Context, roles store.Guild) error { return b.publishRoles(ctx, binding, roles) },
		})
	}
	b.mu.Lock()
	for i := range b.health.Bindings {
		bh := &b.health.Bindings[i]
		if bh.WorkspaceID != binding.WorkspaceID {
			continue
		}
		// Membership comes from READY, GUILD_CREATE, and GUILD_DELETE:
		// a failed attempt does not prove the bot is in the server.
		bh.Provisioned, bh.Error = err == nil || known, ""
		if err != nil {
			bh.Error = "provisioning failed: " + err.Error()
		}
	}
	// The bot left while this pass ran: the workspace stays held.
	departed := b.departures[binding.GuildID] != departures
	if err == nil && !departed {
		b.guilds[binding.WorkspaceID] = rec
		b.provisionedAt[binding.WorkspaceID] = b.now()
		delete(b.departures, binding.GuildID)
	}
	b.mu.Unlock()
	b.categoryMu.Unlock()
	b.saveHealth(ctx)
	if departed {
		log.Printf("discord: the bot left server %s while it was provisioned", binding.GuildID)
		return false
	}
	if err != nil {
		log.Printf("discord: provisioning server %s for workspace %s failed: %v", binding.GuildID, binding.WorkspaceID, err)
		b.noticeProvisioningFailed(ctx, binding, err)
		return false
	}
	b.noticeUp(ctx, binding, rec)
	return true
}

// publishRoles stores and adopts a role change before provisioning's later
// steps. If the change cannot be stored, the workspace is held (no posts)
// rather than left on the former roles.
func (b *Bridge) publishRoles(ctx context.Context, binding config.Binding, roles store.Guild) error {
	b.authority.Lock()
	defer b.authority.Unlock()
	err := b.st.PutGuild(ctx, binding.WorkspaceID, roles)
	b.mu.Lock()
	defer b.mu.Unlock()
	g, ok := b.guilds[binding.WorkspaceID]
	switch {
	case err != nil:
		delete(b.guilds, binding.WorkspaceID)
	case ok && g.GuildID == roles.GuildID:
		g.OperatorRoleID, g.ViewerRoleID = roles.OperatorRoleID, roles.ViewerRoleID
		b.guilds[binding.WorkspaceID] = g
	}
	return err
}

// isMember reports whether the bot is known to be in a binding's guild.
func (b *Bridge) isMember(workspaceID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, bh := range b.health.Bindings {
		if bh.WorkspaceID == workspaceID {
			return bh.BotMember
		}
	}
	return false
}

func (b *Bridge) botID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.botUserID
}

// guild returns the provisioned record of a workspace.
func (b *Bridge) guild(workspaceID string) (store.Guild, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	g, ok := b.guilds[workspaceID]
	return g, ok
}

// guildByID returns the provisioned record and binding of a guild.
func (b *Bridge) guildByID(guildID string) (store.Guild, config.Binding, bool) {
	binding, ok := b.cfg.BindingForGuild(guildID)
	if !ok {
		return store.Guild{}, binding, false
	}
	g, ok := b.guild(binding.WorkspaceID)
	return g, binding, ok
}

// setGuild replaces a provisioned record (category rollover).
func (b *Bridge) setGuild(ctx context.Context, workspaceID string, g store.Guild) error {
	b.mu.Lock()
	b.guilds[workspaceID] = g
	b.mu.Unlock()
	return b.st.PutGuild(ctx, workspaceID, g)
}

func (b *Bridge) setGateway(ctx context.Context, s gateway.State) {
	b.mu.Lock()
	prev := b.health.GatewayState
	b.health.GatewayState = s.Name
	b.health.Reason = s.Reason
	if s.CloseCode != 0 {
		b.health.LastCloseCode = s.CloseCode
	}
	if s.Identifies24h != 0 {
		b.health.IdentifyCount24h = s.Identifies24h
	}
	b.mu.Unlock()
	if s.Name == gateway.StateFatal || s.Name == gateway.StateHalted || s.Name == gateway.StateRefused {
		log.Printf("discord: gateway %s: %s", s.Name, s.Reason)
	}
	b.saveHealth(ctx)
	if s.Name != prev {
		b.gatewayChanged(prev, s)
	}
}

func (b *Bridge) saveHealth(ctx context.Context) {
	b.mu.Lock()
	b.health.CheckedAt = b.now().UTC()
	h := b.health
	h.Bindings = append([]store.BindingHealth(nil), b.health.Bindings...)
	b.mu.Unlock()
	if err := b.st.PutHealth(context.WithoutCancel(ctx), h); err != nil {
		log.Printf("discord: saving health: %v", err)
	}
}

// postStatus writes one line to a guild's #kandev-status channel.
func (b *Bridge) postStatus(ctx context.Context, g store.Guild, text string) {
	if g.StatusChannelID == "" {
		return
	}
	if _, err := b.api.MessageSend(ctx, g.StatusChannelID, &discordgo.MessageSend{Content: text}); err != nil {
		log.Printf("discord: posting to #%s in %s: %v", provision.StatusChannelName, g.GuildID, err)
	}
}
