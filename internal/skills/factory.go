package skills

import "github.com/xavidop/kojo/internal/config"

// ParseFactory reads a .factory/factory.yaml as ReadRepo does: strictly,
// with a merge policy's defaults applied (mode defaults to draft_only) and
// validated. A file with no merge_policy key has a nil MergePolicy.
func ParseFactory(b []byte) (*FactoryFile, error) {
	var f FactoryFile
	if err := strictYAML(b, &f); err != nil {
		return nil, err
	}
	if f.MergePolicy != nil {
		f.MergePolicy.Inherit = false
		f.MergePolicy.ApplyDefaults()
		if err := f.MergePolicy.Validate(); err != nil {
			return nil, err
		}
	}
	return &f, nil
}

// SyncedMergePolicy is the object SyncRepo stores for a factory.yaml's
// merge policy: defaults applied, and the org's trigger_permission, because
// who may trigger work is not the repository's to decide.
func SyncedMergePolicy(mp config.MergePolicy, orgTrigger string) config.MergePolicy {
	mp.Inherit = false
	mp.ApplyDefaults()
	mp.TriggerPermission = orgTrigger
	return mp
}
