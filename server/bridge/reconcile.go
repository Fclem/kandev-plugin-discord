package bridge

import (
	"context"
	"log"
	"time"

	"kandev-plugin-discord/server/channels"
	"kandev-plugin-discord/server/config"
	"kandev-plugin-discord/server/discordapi"
	"kandev-plugin-discord/server/store"
)

// ReconcileInterval is how often every bound workspace is converged.
const ReconcileInterval = 5 * time.Minute

// reconcileLoop reconciles every provisioned workspace periodically.
func (b *Bridge) reconcileLoop(ctx context.Context) {
	t := time.NewTicker(ReconcileInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			b.reconcileAll()
		}
	}
}

// reconcileAll provisions (idempotently: it repairs deleted categories,
// roles, and #kandev-status) and reconciles every bound guild the bot is in
// once its identity is known.
func (b *Bridge) reconcileAll() {
	for _, binding := range b.cfg.Bindings {
		_, known := b.guild(binding.WorkspaceID)
		if known || (b.isMember(binding.WorkspaceID) && b.botID() != "") {
			b.sched.Do("guild:"+binding.GuildID, func(ctx context.Context) { b.provisionAndReconcile(ctx, binding) })
		}
	}
}

// reconcileWorkspace queues a sync for every task that has, or should have,
// a channel, and for every indexed channel whose task vanished. Channels
// missing from the guild listing are read one by one: one Discord no longer
// has (deleted while the bridge was offline) is marked deleted first, so the
// sync recreates it; one the bot cannot view (Discord omits those from the
// listing) has lost access, and is retried. Syncs are idempotent, so an
// unchanged workspace causes no Discord mutation. Channels that have not
// caught up since the last READY (or since a failed delivery) get their
// inbound catch-up queued, after their sync.
func (b *Bridge) reconcileWorkspace(ctx context.Context, binding config.Binding) {
	tasks, err := b.host.ListTasks(ctx, binding.WorkspaceID, b.cfg.IncludeEphemeralTasks)
	if err != nil {
		log.Printf("discord: reconcile workspace %s: listing tasks: %v", binding.WorkspaceID, err)
		return
	}
	index, err := b.st.IndexedChannels(ctx)
	if err != nil {
		log.Printf("discord: reconcile workspace %s: reading channel index: %v", binding.WorkspaceID, err)
		return
	}
	inventory, err := b.api.GuildChannels(ctx, binding.GuildID)
	if err != nil {
		log.Printf("discord: reconcile workspace %s: listing channels: %v", binding.WorkspaceID, err)
		return
	}
	exists := map[string]bool{}
	for _, ch := range inventory {
		exists[ch.ID] = true
	}
	for channelID, ix := range index {
		if ix.WorkspaceID != binding.WorkspaceID || ix.GuildID != binding.GuildID || exists[channelID] {
			continue
		}
		delete(index, channelID)
		gone, err := discordapi.Probe(ctx, b.api, channelID)
		switch {
		case gone:
			b.onTaskAndWait(ix.TaskID, func(ctx context.Context) { b.markGone(ctx, ix.TaskID, channelID) })
		case discordapi.IsForbidden(err):
			b.onTaskAndWait(ix.TaskID, func(ctx context.Context) { b.hidden(ctx, ix.TaskID, channelID, binding, err) })
		case err != nil:
			log.Printf("discord: reconcile workspace %s: reading channel %s: %v", binding.WorkspaceID, channelID, err)
		}
	}
	seen := map[string]bool{}
	for i := range tasks {
		task := &tasks[i]
		seen[task.ID] = true
		if channels.WantOpen(b.cfg, task) {
			b.Kick(task.ID)
			continue
		}
		rec, found, err := b.st.Channel(ctx, task.ID)
		if err == nil && found && rec.Status != store.StatusDeleted {
			b.Kick(task.ID)
		}
	}
	for channelID, ix := range index {
		if ix.WorkspaceID != binding.WorkspaceID {
			continue
		}
		if !seen[ix.TaskID] || ix.GuildID != binding.GuildID {
			b.Kick(ix.TaskID) // task gone, or a channel of a former binding
		}
		if ix.GuildID == binding.GuildID && b.needsCatchUp(channelID) {
			b.catchUp(ix.TaskID, channelID)
		}
	}
	b.reconcileCreations(ctx, binding, seen)
}

// hidden records that the bot cannot view a task's active channel: access
// is lost (one note, retried at each provisioning), and the channel keeps
// its index, so it catches up once Discord shows it again.
func (b *Bridge) hidden(ctx context.Context, taskID, channelID string, binding config.Binding, err error) {
	rec, found, rerr := b.st.Channel(ctx, taskID)
	g, ok := b.guild(binding.WorkspaceID)
	if rerr != nil || !found || !ok || rec.ChannelID != channelID || rec.Status != store.StatusActive {
		return
	}
	b.lostAccess(ctx, rec, channelID, g, err)
}

// reconcileCreations syncs tasks of the creation inventory that the task
// list no longer shows (deleted while the bridge was down), so a channel
// Discord made for them is closed. An entry stays until the task's channel
// is settled: deleted, or closed and reachable through the reverse index
// (which the index sweep above keeps syncing). Until then each pass syncs
// the task again; a partial write (record saved, index lost) is retried.
func (b *Bridge) reconcileCreations(ctx context.Context, binding config.Binding, seen map[string]bool) {
	pending, err := b.st.CreatingTasks(ctx)
	if err != nil {
		log.Printf("discord: reconcile workspace %s: reading the creation inventory: %v", binding.WorkspaceID, err)
		return
	}
	for taskID, ix := range pending {
		if ix.WorkspaceID != binding.WorkspaceID || seen[taskID] {
			continue // listed tasks are synced above
		}
		rec, found, err := b.st.Channel(ctx, taskID)
		if err != nil {
			continue
		}
		// Settled: nothing was created (deleted, failed, or capacity
		// blocked; create clears its intent for those), or the channel is
		// archived and reachable through the index.
		settled := !found
		switch rec.Status {
		case store.StatusDeleted, store.StatusFailed, store.StatusCapacityBlocked:
			settled = true
		case store.StatusArchived:
			if rec.ChannelID == "" {
				settled = true
				break
			}
			owner, indexed, err := b.st.ChannelIndex(ctx, rec.ChannelID)
			if err != nil {
				continue
			}
			settled = indexed && owner.TaskID == taskID
		}
		if !settled {
			b.Kick(taskID)
			continue
		}
		if err := b.st.DeleteCreating(ctx, taskID); err != nil {
			log.Printf("discord: task %s: clearing the creation inventory: %v", taskID, err)
		}
	}
}
