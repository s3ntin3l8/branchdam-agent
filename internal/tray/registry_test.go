package tray

import "testing"

// TestRegistryTitlesAreUnique guards against #187's regression: two entries
// with the same title, which an operator cannot tell apart.
func TestRegistryTitlesAreUnique(t *testing.T) {
	t.Run("Integrations", func(t *testing.T) {
		checkDescriptorTitles(t, "Integrations()", len(Integrations()), func(i int) (id, title string) {
			d := Integrations()[i]
			return string(d.ID), d.Title
		})
	})
}

func checkDescriptorTitles(t *testing.T, registryName string, n int, at func(i int) (id, title string)) {
	t.Helper()
	seenIDs := make(map[string]bool, n)
	seenTitles := make(map[string]bool, n)
	for i := 0; i < n; i++ {
		id, title := at(i)
		if id == "" {
			t.Errorf("%s[%d] has an empty ID", registryName, i)
		}
		if title == "" {
			t.Errorf("%s[%d] (ID %q) has an empty Title", registryName, i, id)
		}
		if seenIDs[id] {
			t.Errorf("%s has a duplicate ID %q", registryName, id)
		}
		seenIDs[id] = true
		if seenTitles[title] {
			t.Errorf("%s has a duplicate Title %q -- two entries in the SAME registry with the same Title is exactly #187's regression", registryName, title)
		}
		seenTitles[title] = true
	}
}

// TestDisplayNameFallsBackToID pins IntegrationStatus.DisplayName's
// Title-else-ID fallback.
func TestDisplayNameFallsBackToID(t *testing.T) {
	t.Run("IntegrationStatus with Title", func(t *testing.T) {
		is := IntegrationStatus{ID: IntegrationLuminar, Title: "Luminar Neo"}
		if got := is.DisplayName(); got != "Luminar Neo" {
			t.Errorf("DisplayName() = %q, want %q", got, "Luminar Neo")
		}
	})
	t.Run("IntegrationStatus without Title falls back to ID", func(t *testing.T) {
		is := IntegrationStatus{ID: IntegrationLuminar}
		if got := is.DisplayName(); got != string(IntegrationLuminar) {
			t.Errorf("DisplayName() = %q, want %q", got, IntegrationLuminar)
		}
	})
}
