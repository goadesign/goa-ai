package modelmetadata

import "errors"

// RecoveryResume marks the transient System message that carries runtime
// recovery or finalization instructions for one planner request.
// reminder.InjectMessages sets it to true for recovery reminders, and the
// runtime sets it on its finalization instruction. The message exists only in
// that request, so the marker never enters stored history. Provider adapters
// that move System messages out of the role sequence read it to keep such a
// request from ending on replayed assistant text. Other adapters ignore it.
const RecoveryResume = "recovery_resume_v1"

// Flag reports whether meta sets the boolean marker key. A present marker must
// be exactly true, the only value its writers record; the error names the key
// but never the stored value.
func Flag(meta map[string]any, key string) (bool, error) {
	value, exists := meta[key]
	if !exists {
		return false, nil
	}
	if set, ok := value.(bool); ok && set {
		return true, nil
	}
	return false, errors.New(key + " must be true")
}
