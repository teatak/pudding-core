package tool

// NormalizeCollaborationTool projects previously shipped tool names when reading history.
// Only the canonical names are executable. See docs/session-collaboration-plan.md for retirement.
func NormalizeCollaborationTool(name string) string {
	switch name {
	case "builtin_subsession_list", "builtin_subtask_list", "builtin_collaboration_list":
		return SubtaskList
	case "builtin_subsession_dispatch", "builtin_subtask_dispatch", "builtin_collaboration_dispatch":
		return SubtaskDispatch
	case "builtin_subsession_send", "builtin_subtask_send", "builtin_collaboration_send":
		return SubtaskSend
	case "builtin_subsession_wait", "builtin_subtask_wait", "builtin_collaboration_wait":
		return SubtaskWait
	case "builtin_subsession_stop", "builtin_subtask_stop", "builtin_collaboration_stop":
		return SubtaskStop
	case "builtin_subsession_archive", "builtin_subtask_archive":
		return SubtaskArchive
	case "builtin_subsession_restore", "builtin_subtask_restore":
		return SubtaskRestore
	case "builtin_subsession_reset":
		return SubtaskReset
	default:
		return name
	}
}
