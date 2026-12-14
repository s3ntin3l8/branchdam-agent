package nodeindex

// Chain tries each non-nil Resolver in order and returns the first match.
// If any resolver returns an error, Chain stops and returns that error.
type Chain []Resolver

// Resolve queries each resolver in c in order until one matches or errors.
func (c Chain) Resolve(path string) (string, bool, error) {
	for _, r := range c {
		if r == nil {
			continue
		}
		uuid, ok, err := r.Resolve(path)
		if err != nil {
			return "", false, err
		}
		if ok {
			return uuid, true, nil
		}
	}
	return "", false, nil
}
