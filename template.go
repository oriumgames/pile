package pile

import "slices"

// Template is a map that any number of worlds can be started from without
// loading it again. Every instance keeps only the chunks it changed.
type Template struct {
	p *Provider
}

// OpenTemplate opens a world as a template. The file is never written.
func OpenTemplate(path string, opts ...Option) (*Template, error) {
	p, err := Open(path, append(slices.Clone(opts), ReadOnly())...)
	if err != nil {
		return nil, err
	}
	return &Template{p: p}, nil
}

// Provider returns the read-only world of the template itself.
func (t *Template) Provider() *Provider { return t.p }

// Instance returns a new world with the content of the template. It is only in
// memory: Close drops its changes, and SaveAs keeps them as a new world.
//
// The options are those of the instance. Its block registry is always that of
// the template.
func (t *Template) Instance(opts ...Option) *Provider {
	p := newProvider(append(slices.Clone(opts), Registry(t.p.conf.blocks)))
	p.base, p.reg = t.p, t.p.reg
	t.p.mu.Lock()
	settings := t.p.settings
	p.userData, p.markers, p.extra = t.p.userData, t.p.markers, t.p.extra
	p.loaded = t.p.loaded
	t.p.mu.Unlock()
	p.settings = cloneSettings(settings) // takes a mutex, see contents
	return p
}

// Close closes the template. Close all instances first: they can no longer read
// chunks from it.
func (t *Template) Close() error { return t.p.Close() }
