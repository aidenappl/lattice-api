package routers

// ContainerRecordsChanged is called after every write that adds, replaces,
// renames, reconfigures or retires container records. initApp points it at the
// name → record cache the runner message handlers resolve through, which
// otherwise keeps serving a replaced record for up to its TTL.
//
// APL-671: a compose update soft-deletes a stack's containers and inserts new
// records under the same names. With no invalidation, the first minute of the
// next deploy (its lifecycle events, the new container's boot lines, its
// started_at) was written against the retired records 904/905 instead of
// 906/907, so the containers the UI shows had no logs and no lifecycle.
var ContainerRecordsChanged func()

// containerRecordsChanged runs the hook if one is set (tests leave it nil).
func containerRecordsChanged() {
	if ContainerRecordsChanged != nil {
		ContainerRecordsChanged()
	}
}
