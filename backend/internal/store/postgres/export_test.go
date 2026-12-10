package postgres

import "io/fs"

// RunMigrationsFrom applies the migrations at the root of files, in place of
// the ones built in.
func (s *Store) RunMigrationsFrom(files fs.FS) error { return s.runMigrations(files, ".") }
