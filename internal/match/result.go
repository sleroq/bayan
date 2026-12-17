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
	switch {
	case d.Duplicate():
		return Result{Kind: Duplicate, Distance: d.P}
	case d.Related && !d.Distinct:
		return Result{Kind: Related, Distance: d.P}
	default:
		return Result{}
	}
}

// Comparison keeps the broader dHash search and ranks every hit on the same scale.
func (d Distance) Comparison() Result {
	if d.D >= 15 {
		return Result{}
	}
	kind := d.Automatic().Kind
	if kind == "" {
		kind = Similar
	}
	return Result{Kind: kind, Distance: d.D}
}

// Prefer an actual repost over a closer template. Visit newest first to break ties.
func (r Result) PreferredTo(other Result) bool {
	if r.Kind == other.Kind {
		return r.Distance < other.Distance
	}
	return r.Kind == Duplicate || (r.Kind == Related && other.Kind == "")
}
