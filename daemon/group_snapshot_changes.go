package daemon

import (
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/protocol/group"
	N "github.com/sagernet/sing/common/network"
)

// Each stream starts with the complete topology. In-place selection changes
// keep the same Instance; a new runtime or network starts a fresh snapshot.
type groupSnapshotState struct {
	instance          *Instance
	generation        uint64
	revision          uint64
	selectionRevision uint64
	groups            []adapter.OutboundGroup
	members           map[string]string
	selected          map[string]string
	expanded          map[string]bool
	aliases           map[string]string
}

func (state *groupSnapshotState) readChanges(service *StartedService) *Groups {
	instance := service.instance
	history := instance.urlTestHistoryStorage
	generation, revision := history.HistoryVersion()
	selectionRevision := service.groupSelectionRevision.Load()
	if state.instance != instance || state.generation != generation {
		full := service.readGroups()
		full.IncrementalStream = true
		*state = groupSnapshotState{
			instance: instance, generation: generation, revision: revision,
			selectionRevision: selectionRevision,
			members:           make(map[string]string), selected: make(map[string]string),
			expanded: make(map[string]bool), aliases: make(map[string]string),
		}
		for _, entry := range full.Group {
			outbound, _ := instance.outboundManager.Outbound(entry.Tag)
			if outboundGroup, ok := outbound.(adapter.OutboundGroup); ok {
				state.groups = append(state.groups, outboundGroup)
			}
			state.selected[entry.Tag] = entry.Selected
			state.expanded[entry.Tag] = entry.IsExpand
			for _, item := range entry.Items {
				state.members[item.Tag] = item.Type
			}
		}
		for tag := range state.selected {
			state.aliases[tag] = state.selectedLeaf(tag)
		}
		return full
	}

	changes := &Groups{IncrementalStream: true, Incremental: true}
	// A repeated explicit selection still needs a confirmation frame.
	selectionChanged := selectionRevision != state.selectionRevision
	state.selectionRevision = selectionRevision
	for _, outboundGroup := range state.groups {
		entry := &Group{Tag: outboundGroup.Tag(), Type: outboundGroup.Type()}
		_, entry.Selectable = outboundGroup.(*group.Selector)
		if selected := outboundGroup.Selected(N.NetworkTCP); selected != nil {
			entry.Selected = selected.Tag()
		}
		if instance.cacheFile != nil {
			entry.IsExpand, _ = instance.cacheFile.LoadGroupExpand(entry.Tag)
		}
		if entry.Selected != state.selected[entry.Tag] || entry.IsExpand != state.expanded[entry.Tag] {
			selectionChanged = true
			state.selected[entry.Tag] = entry.Selected
			state.expanded[entry.Tag] = entry.IsExpand
		}
		changes.Group = append(changes.Group, entry)
	}
	if len(changes.Group) == 0 {
		return nil
	}

	// Latency is keyed by outbound, independently of membership. Keep complete
	// selection metadata for consumers which missed intermediate selections.
	var changed map[string]bool
	items := &changes.Group[0].Items
	state.revision = history.VisitHistoryChanges(generation, state.revision, func(tag string, measurement adapter.URLTestHistory) {
		if kind, found := state.members[tag]; found {
			if changed == nil {
				changed = make(map[string]bool)
			}
			changed[tag] = true
			*items = append(*items, groupSnapshotItem(tag, kind, &measurement))
		}
	})
	for _, outboundGroup := range state.groups {
		tag := outboundGroup.Tag()
		kind, isMember := state.members[tag]
		if !isMember {
			continue
		}
		leaf := state.selectedLeaf(tag)
		previous := state.aliases[tag]
		state.aliases[tag] = leaf
		if !changed[leaf] && leaf == previous {
			continue
		}
		if result := history.LoadURLTestHistoryForGeneration(leaf, generation); result != nil {
			*items = append(*items, groupSnapshotItem(tag, kind, result))
		}
	}
	if !selectionChanged && len(*items) == 0 {
		return nil
	}
	// A previously measured leaf can become active without a new URL test.
	// The native notification needs that result alongside the selection.
	root, found := instance.outboundManager.Outbound("select")
	if !found {
		root = instance.outboundManager.Default()
	}
	if root != nil {
		leaf := state.selectedLeaf(root.Tag())
		if kind, found := state.members[leaf]; found && !changed[leaf] {
			if result := history.LoadURLTestHistoryForGeneration(leaf, generation); result != nil {
				*items = append(*items, groupSnapshotItem(leaf, kind, result))
			}
		}
	}
	return changes
}

func (state *groupSnapshotState) selectedLeaf(tag string) string {
	for range len(state.selected) + 1 {
		selected, isGroup := state.selected[tag]
		if !isGroup || tag == "" {
			return tag
		}
		tag = selected
	}
	return ""
}
