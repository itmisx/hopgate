// Package access says what an operation does, and what somebody may not do.
package access

// Level is a set of effects beyond looking at things.
type Level uint8

const (
	Write  Level = 1 << iota // adds or changes something
	Delete                   // removes something

	Read Level = 0
	// Unclear is for what cannot be judged. Only those who may do everything may
	// do that.
	Unclear = Write | Delete
)
