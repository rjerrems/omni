package quota

// SetBeforeTransaction installs a test hook invoked inside transaction right
// before acquiring LOCK_EX.
func SetBeforeTransaction(s *Store, fn func()) {
	s.beforeTransaction = fn
}
