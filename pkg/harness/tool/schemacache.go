package tool

import (
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	defaultMaxSchemaEntries = 512
	schemaResourceURL       = "https://mass.local/harness/schema"
)

var errInvalidSchema = errors.New("invalid json schema")

type schemaEntry struct {
	key    string
	schema *jsonschema.Schema
}

// SchemaPool is a concurrency-safe LRU cache for compiled JSON Schemas.
type SchemaPool struct {
	mu         sync.RWMutex
	maxEntries int
	entries    map[string]*list.Element
	order      *list.List
}

var defaultSchemas = NewSchemaPool(defaultMaxSchemaEntries)

func NewSchemaPool(maxEntries int) *SchemaPool {
	if maxEntries <= 0 {
		maxEntries = defaultMaxSchemaEntries
	}
	return &SchemaPool{
		maxEntries: maxEntries,
		entries:    make(map[string]*list.Element, min(maxEntries, 32)),
		order:      list.New(),
	}
}

func (p *SchemaPool) Compile(raw []byte) (*jsonschema.Schema, error) {
	key := string(raw)
	p.mu.RLock()
	if elem, ok := p.entries[key]; ok {
		compiled := elem.Value.(*schemaEntry).schema
		p.mu.RUnlock()
		return compiled, nil
	}
	p.mu.RUnlock()

	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidSchema, err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	if err := compiler.AddResource(schemaResourceURL, doc); err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidSchema, err)
	}
	compiled, err := compiler.Compile(schemaResourceURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidSchema, err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if elem, ok := p.entries[key]; ok {
		p.order.MoveToFront(elem)
		return elem.Value.(*schemaEntry).schema, nil
	}
	elem := p.order.PushFront(&schemaEntry{key: key, schema: compiled})
	p.entries[key] = elem
	for p.order.Len() > p.maxEntries {
		oldest := p.order.Back()
		if oldest == nil {
			break
		}
		p.order.Remove(oldest)
		delete(p.entries, oldest.Value.(*schemaEntry).key)
	}
	return compiled, nil
}
