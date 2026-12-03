package daemon

import (
	"github.com/sagernet/sing-box/adapter"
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
	metadata          []*Group
	members           map[string]string
	selected          map[string]string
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
			aliases: make(map[string]string),
		}
		for _, entry := range full.Group {
			outbound, _ := instance.outboundManager.Outbound(entry.Tag)
			if outboundGroup, ok := outbound.(adapter.OutboundGroup); ok {
				state.groups = append(state.groups, outboundGroup)
				state.metadata = append(state.metadata, &Group{
					Tag: entry.Tag, Type: entry.Type, Selectable: entry.Selectable,
					Selected: entry.Selected, IsExpand: entry.IsExpand,
				})
			}
			state.selected[entry.Tag] = entry.Selected
			for _, item := range entry.Items {
				state.members[item.Tag] = item.Type
			}
		}
		for tag := range state.selected {
			state.aliases[tag] = state.selectedLeaf(tag)
		}
		return full
	}

	// A repeated explicit selection still needs a confirmation frame.
	selectionChanged := selectionRevision != state.selectionRevision
	state.selectionRevision = selectionRevision
	for index, outboundGroup := range state.groups {
		entry := state.metadata[index]
		var selectedTag string
		if selected := outboundGroup.Selected(N.NetworkTCP); selected != nil {
			selectedTag = selected.Tag()
		}
		var expanded bool
		if instance.cacheFile != nil {
			expanded, _ = instance.cacheFile.LoadGroupExpand(entry.Tag)
		}
		if selectedTag != entry.Selected || expanded != entry.IsExpand {
			selectionChanged = true
			state.selected[entry.Tag] = selectedTag
			state.metadata[index] = &Group{
				Tag: entry.Tag, Type: entry.Type, Selectable: entry.Selectable,
				Selected: selectedTag, IsExpand: expanded,
			}
		}
	}
	if len(state.metadata) == 0 {
		return nil
	}

	// Latency is keyed by outbound, independently of membership. Keep complete
	// selection metadata for consumers which missed intermediate selections.
	var changed map[string]adapter.URLTestHistory
	var items []*GroupItem
	state.revision = history.VisitHistoryChanges(generation, state.revision, func(tag string, measurement adapter.URLTestHistory) {
		if kind, found := state.members[tag]; found {
			if changed == nil {
				changed = make(map[string]adapter.URLTestHistory)
			}
			changed[tag] = measurement
			items = append(items, groupSnapshotItem(tag, kind, &measurement))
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
		if result, found := changed[leaf]; found {
			items = append(items, groupSnapshotItem(tag, kind, &result))
			continue
		}
		if leaf == previous {
			continue
		}
		if result := history.LoadURLTestHistoryForGeneration(leaf, generation); result != nil {
			items = append(items, groupSnapshotItem(tag, kind, result))
		} else {
			items = append(items, groupSnapshotItem(tag, kind, &adapter.URLTestHistory{
				Status: adapter.URLTestStatusCleared,
			}))
		}
	}
	if !selectionChanged && len(items) == 0 {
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
		if kind, found := state.members[leaf]; found {
			if _, sent := changed[leaf]; !sent {
				if result := history.LoadURLTestHistoryForGeneration(leaf, generation); result != nil {
					items = append(items, groupSnapshotItem(leaf, kind, result))
				}
			}
		}
	}
	// Each sent frame owns its slice. Unchanged metadata objects are immutable
	// and reused across frames, while the first entry carries this frame's items.
	groups := append([]*Group(nil), state.metadata...)
	if len(items) > 0 {
		first := groups[0]
		groups[0] = &Group{
			Tag: first.Tag, Type: first.Type, Selectable: first.Selectable,
			Selected: first.Selected, IsExpand: first.IsExpand, Items: items,
		}
	}
	return &Groups{Group: groups, IncrementalStream: true, Incremental: true}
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
