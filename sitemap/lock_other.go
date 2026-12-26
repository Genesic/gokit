//go:build !unix

package sitemap

// lock does nothing where flock is missing: two runs at once are not refused.
func lock(string) (func(), error) { return func() {}, nil }
