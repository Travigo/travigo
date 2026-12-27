package routes

import (
	"strings"

	"github.com/gofiber/fiber/v2"
)

// Score names before Elasticsearch collapses and limits the result set.
// A country prefix is a preference only: imported IDs are not universally ISO-coded.
func stopSearchQuery(name string, modes []string, country string) fiber.Map {
	names := []string{name}
	normalized := strings.Join(strings.Fields(strings.ToLower(strings.ReplaceAll(name, "’", "'"))), " ")
	for _, suffix := range []string{" railway station", " train station", " rail station", " station"} {
		if base, ok := strings.CutSuffix(normalized, suffix); ok && base != "" {
			names = append(names, base+" rail station", base)
			break
		}
	}
	matches := []any{
		fiber.Map{"term": fiber.Map{"PrimaryIdentifier.keyword": fiber.Map{"value": name, "boost": 100, "case_insensitive": true}}},
		fiber.Map{"term": fiber.Map{"OtherIdentifiers.keyword": fiber.Map{"value": name, "boost": 60, "case_insensitive": true}}},
	}
	exactName := func(value string, boost int) fiber.Map {
		return fiber.Map{"term": fiber.Map{"PrimaryName.keyword": fiber.Map{"value": value, "boost": boost, "case_insensitive": true}}}
	}
	for i, n := range names {
		boost := []int{50, 35, 12}[i]
		matches = append(matches,
			exactName(n, boost),
			fiber.Map{"match_phrase_prefix": fiber.Map{"AlternativeNames": fiber.Map{"query": n}}},
			fiber.Map{"match_phrase_prefix": fiber.Map{"PrimaryName.search_as_you_type": fiber.Map{"query": n, "boost": len(names) - i}}},
		)
	}
	// A bare place name should also find its station without boosting every
	// street or stop that contains the same place name.
	if len(names) == 1 {
		matches = append(matches, exactName(normalized+" rail station", 35), exactName(normalized+" station", 35))
	}
	filters := []any{}
	if len(modes) > 0 {
		filters = append(filters, fiber.Map{"terms": fiber.Map{"TransportTypes.keyword": modes}})
	}
	relevance := fiber.Map{"must": fiber.Map{"dis_max": fiber.Map{"queries": matches}}, "filter": filters}
	if country != "" {
		prefix := strings.ToLower(country) + "-"
		relevance["should"] = fiber.Map{"constant_score": fiber.Map{
			"filter": fiber.Map{"bool": fiber.Map{"should": []any{
				fiber.Map{"prefix": fiber.Map{"PrimaryIdentifier.keyword": prefix}},
				fiber.Map{"prefix": fiber.Map{"OtherIdentifiers.keyword": prefix}},
			}}}, "boost": 80,
		}}
	}
	return fiber.Map{"query": fiber.Map{"bool": relevance}, "collapse": fiber.Map{"field": "PrimaryIdentifier.keyword"}}
}
