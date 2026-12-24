package policy

// Budgets section.
// The review-head budget is review.l1.max_heads.
type Budgets struct {
	AttemptsPerUnit int           `yaml:"attempts_per_unit" json:"attempts_per_unit"`
	TrainCapacity   TrainCapacity `yaml:"train_capacity" json:"train_capacity"`
}

// TrainCapacity caps the units on one train; the cap halves when more than
// FailuresOver of the last Window train-level checks failed.
type TrainCapacity struct {
	Max       int       `yaml:"max" json:"max"`
	HalveWhen HalveWhen `yaml:"halve_when" json:"halve_when"`
}

// HalveWhen is the capacity-halving trigger. Window 0 means the default
// (10); FailuresOver unset means the default (1), and an explicit 0 halves
// after the first failed check.
type HalveWhen struct {
	Window       int  `yaml:"window" json:"window"`
	FailuresOver *int `yaml:"failures_over" json:"failures_over"`
}

// Failures is FailuresOver with its default applied.
func (h HalveWhen) Failures() int {
	if h.FailuresOver == nil {
		return 1
	}
	return *h.FailuresOver
}

func (b *Budgets) setDefaults() {
	if b.AttemptsPerUnit == 0 {
		b.AttemptsPerUnit = 2
	}
	if b.TrainCapacity.Max == 0 {
		b.TrainCapacity.Max = 24
	}
	if b.TrainCapacity.HalveWhen.Window == 0 {
		b.TrainCapacity.HalveWhen.Window = 10
	}
	if b.TrainCapacity.HalveWhen.FailuresOver == nil {
		one := 1
		b.TrainCapacity.HalveWhen.FailuresOver = &one
	}
}

func (b *Budgets) validate(pr *problems) {
	if b.AttemptsPerUnit < 0 || b.TrainCapacity.Max < 0 || b.TrainCapacity.HalveWhen.Window < 0 || b.TrainCapacity.HalveWhen.Failures() < 0 {
		pr.add("budgets", "values must be positive")
	}
}

// Effective is the capacity in force given the outcomes of the train-level
// checks in log order (true = passed): Max, halved (at least 1) when more
// than FailuresOver of the last Window outcomes failed. failed counts the
// failures in that window. Pure: board, the judge and replay share it.
func (c TrainCapacity) Effective(passed []bool) (limit, failed int) {
	window := passed
	if c.HalveWhen.Window > 0 && len(window) > c.HalveWhen.Window {
		window = window[len(window)-c.HalveWhen.Window:]
	}
	for _, ok := range window {
		if !ok {
			failed++
		}
	}
	limit = c.Max
	if failed > c.HalveWhen.Failures() {
		limit = max(c.Max/2, 1)
	}
	return limit, failed
}
