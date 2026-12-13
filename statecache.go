package main

import (
	"encoding/json"
	"log"
	"sync"

	"github.com/GcZuRi1886/system-info-provider/types"
)

// stateCache keeps the last emitted message per data type, so new socket
// subscribers get a snapshot right away and unchanged states are not re-sent.
var stateCache = struct {
	sync.RWMutex
	wrappers map[string]types.Wrapper
	json     map[string]string
}{wrappers: map[string]types.Wrapper{}, json: map[string]string{}}

// emitIfChanged caches the state of dataType and emits it unless it is
// identical to the last emitted one.
func emitIfChanged(emit func(dataType string, data any), dataType string, data any) {
	wrapper := types.Wrapper{Type: dataType, Data: data}
	encoded, err := json.Marshal(wrapper)
	if err != nil {
		log.Printf("Failed to marshal %s state: %v", dataType, err)
		return
	}

	stateCache.Lock()
	if stateCache.json[dataType] == string(encoded) {
		stateCache.Unlock()
		return
	}
	stateCache.json[dataType] = string(encoded)
	stateCache.wrappers[dataType] = wrapper
	stateCache.Unlock()

	emit(dataType, wrapper)
}

// getCachedState returns the last emitted state of dataType, if any
func getCachedState(dataType string) (types.Wrapper, bool) {
	stateCache.RLock()
	defer stateCache.RUnlock()
	w, ok := stateCache.wrappers[dataType]
	return w, ok
}
