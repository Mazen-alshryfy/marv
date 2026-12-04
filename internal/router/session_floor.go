package router

import (
	"maps"

	"github.com/mwpastore/marv/internal/config"
)

// recordClassFloor notes that this decision classified the session into class
// in complex virtual model vmID, so CommitSessionPin carries it into the pin's
// Floors. The map is replaced rather than mutated: it may be shared with the
// pin it was read from, which other requests can read concurrently.
func (d *Decision) recordClassFloor(vmID, class string) {
	if !d.sessionsActive || d.sessionFloors[vmID] == class {
		return
	}
	next := make(map[string]string, len(d.sessionFloors)+1)
	maps.Copy(next, d.sessionFloors)
	next[vmID] = class
	d.sessionFloors = next
}

// classFloorIndex returns the current declaration index of the floor class in
// vm, or -1 for no floor. The floor is remembered by name, so a config swap that
// reorders classes moves the floor with its class; a class that no longer
// exists imposes no floor.
func classFloorIndex(vm *config.VirtualModel, class string) int {
	if class == "" {
		return -1
	}
	for i, cls := range vm.Classes {
		if cls.Name == class {
			return i
		}
	}
	return -1
}
