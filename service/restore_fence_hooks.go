package service

// Restore-fence API integration tests live in package api while the existing
// pause points for in-flight client writes are package-private service seams.
// These two setters are test-only adapters around those existing seam vars;
// production leaves them nil and no request field, environment variable or
// runtime switch reads them.
func SetRestoreFenceClientSingleAfterLoadHookForTest(hook func()) func() {
	previous := clientSingleAfterLoadHook
	clientSingleAfterLoadHook = hook
	return func() { clientSingleAfterLoadHook = previous }
}

func SetRestoreFenceClientBatchAfterVerifyHookForTest(hook func()) func() {
	previous := clientBatchAfterVerifyHook
	clientBatchAfterVerifyHook = hook
	return func() { clientBatchAfterVerifyHook = previous }
}
