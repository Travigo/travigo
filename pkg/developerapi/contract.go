package developerapi

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gofiber/fiber/v2"
)

type openAPIParameter struct {
	Name     string        `json:"name"`
	In       string        `json:"in"`
	Required bool          `json:"required"`
	Schema   openAPISchema `json:"schema"`
}

type openAPISchema struct {
	Format  string   `json:"format"`
	Enum    []string `json:"enum"`
	Minimum *int     `json:"minimum"`
	Maximum *int     `json:"maximum"`
}

type openAPIContent struct {
	Schema json.RawMessage `json:"schema"`
}

type openAPIResponse struct {
	Content map[string]openAPIContent `json:"content"`
	Headers map[string]struct {
		Schema struct {
			Type string `json:"type"`
		} `json:"schema"`
	} `json:"headers"`
}

type openAPIOperation struct {
	OperationID   string                     `json:"operationId"`
	RequiredScope string                     `json:"x-required-scope"`
	QuotaGroup    string                     `json:"x-quota-group"`
	CostUnits     int64                      `json:"x-cost-units"`
	Parameters    []openAPIParameter         `json:"parameters"`
	Responses     map[string]openAPIResponse `json:"responses"`
}

type openAPIRoot struct {
	Paths      map[string]map[string]json.RawMessage `json:"paths"`
	Components struct {
		Schemas map[string]json.RawMessage `json:"schemas"`
	} `json:"components"`
}

// ValidateContract checks operation policy, required path inputs and success
// schemas against the embedded reference.
func ValidateContract() error {
	var document openAPIRoot
	if err := json.Unmarshal(openAPIDocument, &document); err != nil {
		return fmt.Errorf("decode developer API OpenAPI document: %w", err)
	}
	if len(document.Components.Schemas["Problem"]) == 0 || len(document.Components.Schemas["TransportObject"]) == 0 ||
		len(document.Components.Schemas["TransportList"]) == 0 || len(document.Components.Schemas["TransportSearchResult"]) == 0 ||
		len(document.Components.Schemas["PlannerResults"]) == 0 || len(document.Components.Schemas["LegacyError"]) == 0 {
		return fmt.Errorf("OpenAPI is missing shared response schemas")
	}
	if !schemaHasType(document.Components.Schemas["TransportObject"], "object") ||
		!schemaHasType(document.Components.Schemas["TransportList"], "array") ||
		!schemaHasProperty(document.Components.Schemas["TransportSearchResult"], "stops", "array", true, document.Components.Schemas) ||
		!schemaHasProperty(document.Components.Schemas["PlannerResults"], "JourneyPlans", "array", true, document.Components.Schemas) ||
		!schemaHasProperty(document.Components.Schemas["PlannerResults"], "OriginStop", "object", true, document.Components.Schemas) ||
		!schemaHasProperty(document.Components.Schemas["PlannerResults"], "DestinationStop", "object", true, document.Components.Schemas) ||
		!schemaHasProperty(document.Components.Schemas["PlannerResults"], "SearchTruncated", "boolean", true, document.Components.Schemas) ||
		!schemaHasProperty(document.Components.Schemas["LegacyError"], "error", "string", true, document.Components.Schemas) {
		return fmt.Errorf("OpenAPI transport response shapes do not match runtime handlers")
	}
	actual := make(map[string]openAPIOperation)
	for path, methods := range document.Paths {
		for method, raw := range methods {
			if method != "get" {
				return fmt.Errorf("OpenAPI contains unsupported public method %s %s", method, path)
			}
			var operation openAPIOperation
			if err := json.Unmarshal(raw, &operation); err != nil {
				return fmt.Errorf("decode OpenAPI operation %s %s: %w", method, path, err)
			}
			if operation.OperationID == "" || operation.RequiredScope == "" || operation.QuotaGroup == "" || operation.CostUnits <= 0 {
				return fmt.Errorf("OpenAPI operation %s %s is missing its admission policy", method, path)
			}
			response, ok := operation.Responses["200"]
			responseSchema := response.Content["application/json"].Schema
			validResponseSchema := validSchemaReference(responseSchema, transportResponseSchema(operation.OperationID))
			if operation.OperationID == "journeys.get" {
				validResponseSchema = validSchemaReferences(responseSchema, []string{"Journey", "RealtimeJourney"})
			}
			if !ok || !validResponseSchema {
				return fmt.Errorf("OpenAPI operation %s %s is missing its success response schema", method, path)
			}
			if !hasIntegerHeader(response, "Travigo-RateLimit-Limit") || !hasIntegerHeader(response, "Travigo-RateLimit-Remaining") {
				return fmt.Errorf("OpenAPI operation %s %s is missing its rate-limit headers", method, path)
			}
			badRequest, ok := operation.Responses["400"]
			if !ok || !validSchemaReference(badRequest.Content["application/problem+json"].Schema, "Problem") ||
				!validSchemaReference(badRequest.Content["application/json"].Schema, "LegacyError") {
				return fmt.Errorf("OpenAPI operation %s %s is missing its bad-request response schemas", method, path)
			}
			for _, status := range []string{"401", "403", "429", "503"} {
				errorResponse, exists := operation.Responses[status]
				if !exists || !validSchemaReference(errorResponse.Content["application/problem+json"].Schema, "Problem") {
					return fmt.Errorf("OpenAPI operation %s %s is missing problem schema for %s", method, path, status)
				}
			}
			for _, status := range []string{"404", "500", "502"} {
				if errorResponse, exists := operation.Responses[status]; exists &&
					!validSchemaReference(errorResponse.Content["application/json"].Schema, "LegacyError") {
					return fmt.Errorf("OpenAPI operation %s %s is missing handler error schema for %s", method, path, status)
				}
			}
			if !hasIntegerHeader(operation.Responses["429"], "Retry-After") {
				return fmt.Errorf("OpenAPI operation %s %s is missing Retry-After for 429", method, path)
			}
			if !validSchemaReference(operation.Responses["503"].Content["application/json"].Schema, "LegacyError") {
				return fmt.Errorf("OpenAPI operation %s %s is missing the handler error schema for 503", method, path)
			}
			for _, parameter := range operation.Parameters {
				if parameter.In == "path" && !parameter.Required {
					return fmt.Errorf("OpenAPI path parameter %s on %s must be required", parameter.Name, path)
				}
			}
			if operation.OperationID == "stops.search" && !hasRequiredParameter(operation.Parameters, "name", "query") {
				return fmt.Errorf("OpenAPI stop search must require its name parameter")
			}
			if operation.OperationID == "stops.search" && !hasEnumParameter(operation.Parameters, "view", "web") {
				return fmt.Errorf("OpenAPI stop search view must match the supported web format")
			}
			if operation.OperationID == "realtime_journeys.get" && !hasEnumParameter(operation.Parameters, "path_format", "calls") {
				return fmt.Errorf("OpenAPI realtime journey path_format must match the supported calls format")
			}
			if operation.OperationID == "journeys.get" && (!hasEnumParameter(operation.Parameters, "path_format", "calls") || !hasStringFormatParameter(operation.Parameters, "date", "date")) {
				return fmt.Errorf("OpenAPI journey path_format and service date must match the handler contract")
			}
			if (operation.OperationID == "stops.departures" || operation.OperationID == "stops.arrivals") && !hasIntegerBoundsParameter(operation.Parameters, "count", 1, 100) {
				return fmt.Errorf("OpenAPI board count bounds must match handler behavior")
			}
			key := method + " " + path
			if _, exists := actual[key]; exists {
				return fmt.Errorf("OpenAPI operation %s is duplicated", key)
			}
			actual[key] = operation
		}
	}
	if len(actual) != len(operations) {
		return fmt.Errorf("OpenAPI has %d operations; runtime app-key policy has %d", len(actual), len(operations))
	}
	for _, policy := range operations {
		key := "get " + policy.Template
		documented, ok := actual[key]
		if !ok {
			return fmt.Errorf("runtime operation %s (%s) is missing from OpenAPI", policy.ID, key)
		}
		if documented.OperationID != policy.ID || documented.RequiredScope != policy.Scope || documented.QuotaGroup != policy.Group || documented.CostUnits != policy.Cost {
			return fmt.Errorf("OpenAPI admission policy differs for %s", key)
		}
		delete(actual, key)
	}
	if len(actual) > 0 {
		for key := range actual {
			return fmt.Errorf("OpenAPI operation %s is not enabled for app keys", key)
		}
	}
	return nil
}

func hasRequiredParameter(parameters []openAPIParameter, name, location string) bool {
	for _, parameter := range parameters {
		if parameter.Name == name && parameter.In == location && parameter.Required {
			return true
		}
	}
	return false
}

func hasEnumParameter(parameters []openAPIParameter, name, enum string) bool {
	for _, parameter := range parameters {
		if parameter.Name == name {
			for _, value := range parameter.Schema.Enum {
				if value == enum {
					return true
				}
			}
		}
	}
	return false
}

func hasStringFormatParameter(parameters []openAPIParameter, name, format string) bool {
	for _, parameter := range parameters {
		if parameter.Name == name && parameter.In == "query" && parameter.Schema.Format == format {
			return true
		}
	}
	return false
}

func hasIntegerBoundsParameter(parameters []openAPIParameter, name string, minimum, maximum int) bool {
	for _, parameter := range parameters {
		if parameter.Name == name && parameter.In == "query" && parameter.Schema.Minimum != nil && parameter.Schema.Maximum != nil &&
			*parameter.Schema.Minimum == minimum && *parameter.Schema.Maximum == maximum {
			return true
		}
	}
	return false
}

func hasIntegerHeader(response openAPIResponse, name string) bool {
	header, ok := response.Headers[name]
	return ok && header.Schema.Type == "integer"
}

func validSchemaReference(raw json.RawMessage, name string) bool {
	var reference struct {
		Ref string `json:"$ref"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &reference) != nil {
		return false
	}
	return reference.Ref == "#/components/schemas/"+name
}

func validSchemaReferences(raw json.RawMessage, names []string) bool {
	var schema struct {
		OneOf []struct {
			Ref string `json:"$ref"`
		} `json:"oneOf"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &schema) != nil || len(schema.OneOf) != len(names) {
		return false
	}
	for _, name := range names {
		found := false
		for _, item := range schema.OneOf {
			if item.Ref == "#/components/schemas/"+name {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func schemaHasType(raw json.RawMessage, expected string) bool {
	var schema struct {
		Type string `json:"type"`
	}
	return len(raw) > 0 && json.Unmarshal(raw, &schema) == nil && schema.Type == expected
}

func schemaHasProperty(raw json.RawMessage, name, expectedType string, required bool, schemas map[string]json.RawMessage) bool {
	var schema struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &schema) != nil {
		return false
	}
	property := schema.Properties[name]
	if !schemaHasType(property, expectedType) {
		var reference struct {
			Ref string `json:"$ref"`
		}
		if json.Unmarshal(property, &reference) != nil || !strings.HasPrefix(reference.Ref, "#/components/schemas/") {
			return false
		}
		refName := strings.TrimPrefix(reference.Ref, "#/components/schemas/")
		if !schemaHasType(schemas[refName], expectedType) {
			return false
		}
	}
	if !required {
		return true
	}
	for _, value := range schema.Required {
		if value == name {
			return true
		}
	}
	return false
}

func transportResponseSchema(operationID string) string {
	switch operationID {
	case "stops.search":
		return "TransportSearchResult"
	case "stops.get":
		return "Stop"
	case "stops.departures", "stops.arrivals":
		return "DepartureBoardList"
	case "services.get":
		return "Service"
	case "operators.get":
		return "Operator"
	case "journeys.get":
		return "Journey"
	case "realtime_journeys.get":
		return "RealtimeJourney"
	case "service_alerts.stop", "service_alerts.matching":
		return "ServiceAlertList"
	case "planner.plan":
		return "PlannerResults"
	default:
		return "TransportObject"
	}
}

// ValidateFiberRoutes checks that every documented app-key operation maps to
// an actual registered GET handler, including Fiber's named path parameters.
func ValidateFiberRoutes(stack [][]*fiber.Route) error {
	registered := make(map[string]int)
	for _, routes := range stack {
		for _, route := range routes {
			if route == nil || !strings.EqualFold(route.Method, fiber.MethodGet) {
				continue
			}
			registered[normalizeRouteTemplate(route.Path)]++
		}
	}
	for _, policies := range [][]operationPolicy{operations, browserOnlyOperations} {
		for _, operation := range policies {
			path := normalizeRouteTemplate(operation.Template)
			if registered[path] == 0 {
				return fmt.Errorf("runtime GET route for transport operation %s (%s) is not registered", operation.ID, operation.Template)
			}
		}
	}
	return nil
}

func normalizeRouteTemplate(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, part := range parts {
		if strings.HasPrefix(part, ":") || strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			parts[i] = "{}"
		} else {
			parts[i] = strings.ToLower(part)
		}
	}
	return "/" + strings.Join(parts, "/")
}
