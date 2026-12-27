package store

import "context"

// ForRequest returns a view of d for reads that are only worth finishing while
// one HTTP request is alive. Once ctx ends, the per-word lookup loops stop and
// return what they have so far, so callers must check RequestErr (or ctx)
// before using a result.
//
// Only those loops look at ctx. It is never handed to SQLite, so nothing can
// cancel a write halfway, not even one made through a view by mistake.
func (d *DB) ForRequest(ctx context.Context) *DB {
	root := d
	if d.root != nil {
		root = d.root
	}
	return &DB{db: d.db, root: root, ctx: ctx}
}

// RequestErr is non-nil once the request behind a ForRequest view has ended.
// It is always nil on the DB itself.
func (d *DB) RequestErr() error {
	if d.ctx == nil {
		return nil
	}
	return d.ctx.Err()
}
