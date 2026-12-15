package main

import "strings"

// repeatedPaths collects a repeatable string flag (e.g. -f a.yaml -f b.yaml -f dir/) in order.
type repeatedPaths []string

func (p *repeatedPaths) String() string {
	return strings.Join(*p, ", ")
}

func (p *repeatedPaths) Set(value string) error {
	*p = append(*p, value)
	return nil
}
