package plan

// Fixed returns a planner that always answers steps, with DefHash filled,
// for tests of callers that need a plan. stable contract.
func Fixed(steps ...Step) func(dir string, files []string, level string) ([]Step, error) {
	return func(dir string, files []string, level string) ([]Step, error) {
		var out []Step
		for _, s := range steps {
			if s.Level == "" || s.Level == level {
				s.DefHash = s.Hash()
				out = append(out, s)
			}
		}
		return out, nil
	}
}
