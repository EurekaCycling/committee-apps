package mail

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
)

type memObject struct {
	data []byte
	etag string
	tags map[string]string
}

// memStore is an in-memory Store with S3-like conditional write semantics.
type memStore struct {
	mu      sync.Mutex
	objects map[string]memObject
	version int
	// conflictOnce makes the next conditional Put on this key fail once.
	conflictOnce map[string]bool
}

func newMemStore() *memStore {
	return &memStore{objects: map[string]memObject{}, conflictOnce: map[string]bool{}}
}

func (m *memStore) Get(_ context.Context, key string) (Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[key]
	if !ok {
		return Object{}, ErrNotFound
	}
	return Object{Data: obj.data, ETag: obj.etag}, nil
}

func (m *memStore) Put(_ context.Context, key string, data []byte, opts PutOptions) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, exists := m.objects[key]
	if (opts.IfMatch != "" || opts.IfNoneMatch) && m.conflictOnce[key] {
		delete(m.conflictOnce, key)
		return ErrPreconditionFailed
	}
	if opts.IfNoneMatch && exists {
		return ErrPreconditionFailed
	}
	if opts.IfMatch != "" && (!exists || existing.etag != opts.IfMatch) {
		return ErrPreconditionFailed
	}
	m.version++
	m.objects[key] = memObject{data: append([]byte(nil), data...), etag: fmt.Sprintf("\"%d\"", m.version), tags: opts.Tags}
	return nil
}

func (m *memStore) Exists(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok, nil
}

func (m *memStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *memStore) SetTags(_ context.Context, key string, tags map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[key]
	if !ok {
		return ErrNotFound
	}
	obj.tags = tags
	m.objects[key] = obj
	return nil
}

func (m *memStore) keys(prefix string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

type sentMail struct {
	source       string
	destinations []string
	raw          []byte
}

type fakeSender struct {
	sent []sentMail
	err  error
}

func (f *fakeSender) SendRaw(_ context.Context, source string, destinations []string, raw []byte) error {
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, sentMail{source: source, destinations: destinations, raw: raw})
	return nil
}
