package match

type Kind string

const (
	Duplicate Kind = "duplicate"
	Related   Kind = "related"
	Similar   Kind = "similar" // Only surfaced by /compare.
)

type Result struct {
	Kind     Kind
	Distance int
}

func Video(distance int) Result {
	if distance < 10 {
		return Result{Kind: Duplicate, Distance: distance}
	}
	return Result{}
}

func (d Distance) Automatic() Result {
	if d.P >= 10 || d.D >= 15 || d.Distinct {
		return Result{}
	}
	if d.Related {
		return Result{Kind: Related, Distance: d.P}
	}
	return Result{Kind: Duplicate, Distance: d.P}
}

// Comparison widens the perceptual gate slightly while still dropping distinct hits.
func (d Distance) Comparison() Result {
	if d.D >= 15 || d.Distinct {
		return Result{}
	}
	if auto := d.Automatic(); auto.Kind != "" {
		return auto
	}
	if d.P < 14 || d.Similar {
		return Result{Kind: Similar, Distance: d.P}
	}
	return Result{}
}

func kindRank(k Kind) int {
	switch k {
	case Duplicate:
		return 3
	case Related:
		return 2
	case Similar:
		return 1
	default:
		return 0
	}
}

// Prefer stronger match kinds, then closer perceptual distance. Visit newest first to break ties.
func (r Result) PreferredTo(other Result) bool {
	if ra, rb := kindRank(r.Kind), kindRank(other.Kind); ra != rb {
		return ra > rb
	}
	return r.Distance < other.Distance
}
