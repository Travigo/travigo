package gtfs

import (
	"os"
	"regexp"
)

// ATD wraps names such as Kultūras centrs "Ulbrokas Pērle" in quotes
// without escaping the inner pair. Fix only that pattern in the extracted
// stop_name and stop_headsign columns. LazyQuotes can swallow subsequent rows.
func repairATDQuotes(files map[string]string) error {
	for name, prefix := range map[string]string{
		"stops.txt":      `[0-9]+, *[0-9]+,`,
		"stop_times.txt": `[0-9]+, *[0-9:]+, *[0-9:]+, *[0-9]+, *[0-9]+,`,
	} {
		data, err := os.ReadFile(files[name])
		if err != nil {
			return err
		}
		pattern := regexp.MustCompile(`(?m)^(` + prefix + ` *"[^",\r\n]+)"([^",\r\n]+)"",`)
		fixed := pattern.ReplaceAll(data, []byte(`$1""$2""",`))
		if len(fixed) != len(data) {
			if err := os.WriteFile(files[name], fixed, 0600); err != nil {
				return err
			}
		}
	}
	return nil
}
