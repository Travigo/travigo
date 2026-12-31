package mcpserver

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/travigo/travigo/pkg/ctdf"
)

var stopModes = []string{
	string(ctdf.TransportTypeBus), string(ctdf.TransportTypeCoach), string(ctdf.TransportTypeTram),
	string(ctdf.TransportTypeTaxi), string(ctdf.TransportTypeTaxiBus), string(ctdf.TransportTypeRail),
	string(ctdf.TransportTypeMetro), string(ctdf.TransportTypeFerry), string(ctdf.TransportTypeAirport),
	string(ctdf.TransportTypeCableCar), string(ctdf.TransportTypeFunicular), string(ctdf.TransportTypeUnknown),
}

func canonicalStopMode(value string) (string, error) {
	value = strings.TrimSpace(value)
	if strings.EqualFold(value, "train") || strings.EqualFold(value, "railway") {
		return string(ctdf.TransportTypeRail), nil
	}
	for _, mode := range stopModes {
		if strings.EqualFold(value, mode) {
			return mode, nil
		}
	}
	return "", fmt.Errorf("unsupported transport_type %q. Use one of %s", value, strings.Join(stopModes, ", "))
}

type toolInput struct {
	Country                   string   `json:"country,omitempty"`
	ID                        string   `json:"id,omitempty"`
	Identifiers               string   `json:"identifiers,omitempty"`
	Origin                    string   `json:"origin,omitempty"`
	Destination               string   `json:"destination,omitempty"`
	Name                      string   `json:"name,omitempty"`
	TransportType             []string `json:"transport_type,omitempty"`
	View                      string   `json:"view,omitempty"`
	Count                     *int     `json:"count,omitempty"`
	Order                     string   `json:"order,omitempty"`
	ReturnDatetime            string   `json:"return_datetime,omitempty"`
	ReturnArriveBy            string   `json:"return_arrive_by,omitempty"`
	ArriveBy                  string   `json:"arrive_by,omitempty"`
	ExcludeJourney            string   `json:"exclude_journey,omitempty"`
	Datetime                  string   `json:"datetime,omitempty"`
	PathFormat                string   `json:"path_format,omitempty"`
	Date                      string   `json:"date,omitempty"`
	RealtimeOnly              *bool    `json:"realtime_only,omitempty"`
	MaxChanges                *int     `json:"max_changes,omitempty"`
	MaxTransferDistanceMetres *int     `json:"max_transfer_distance_metres,omitempty"`
	MaxJourneyDurationMinutes *int     `json:"max_journey_duration_minutes,omitempty"`
	IncludeFares              *bool    `json:"include_fares,omitempty"`
	FareAge                   *int     `json:"fare_age,omitempty"`
	FareCards                 string   `json:"fare_cards,omitempty"`
	FareRider                 string   `json:"fare_rider,omitempty"`
	FareMedia                 string   `json:"fare_media,omitempty"`
}

func (in toolInput) values() (map[string]string, url.Values, error) {
	path := map[string]string{}
	query := url.Values{}
	for key, value := range map[string]string{"id": in.ID, "identifiers": in.Identifiers, "origin": in.Origin, "destination": in.Destination} {
		if value != "" {
			path[key] = value
		}
	}
	if in.Country != "" {
		query.Set("country", strings.ToLower(in.Country))
	}
	if in.Name != "" {
		query.Set("name", in.Name)
	}
	for _, v := range in.TransportType {
		if len(v) > 64 {
			return nil, nil, fmt.Errorf("transport_type values must be at most 64 characters")
		}
		for part := range strings.SplitSeq(v, ",") {
			mode, err := canonicalStopMode(part)
			if err != nil {
				return nil, nil, err
			}
			query.Add("transport_type", mode)
		}
	}
	for k, v := range map[string]string{"view": in.View, "datetime": in.Datetime, "arrive_by": in.ArriveBy, "return_datetime": in.ReturnDatetime, "return_arrive_by": in.ReturnArriveBy, "exclude_journey": in.ExcludeJourney, "path_format": in.PathFormat, "date": in.Date, "fare_cards": in.FareCards, "fare_rider": in.FareRider, "fare_media": in.FareMedia} {
		if v != "" {
			query.Set(k, v)
		}
	}
	if in.Count != nil {
		if *in.Count < 1 || *in.Count > 100 {
			return nil, nil, fmt.Errorf("count must be between 1 and 100")
		}
		query.Set("count", fmt.Sprint(*in.Count))
	}
	if in.Order != "" {
		if in.Order != "recommended" && in.Order != "earliest" {
			return nil, nil, fmt.Errorf("order must be recommended or earliest")
		}
		query.Set("order", in.Order)
	}
	if in.RealtimeOnly != nil {
		query.Set("realtime_only", fmt.Sprint(*in.RealtimeOnly))
	}
	if in.MaxChanges != nil {
		if *in.MaxChanges < 0 || *in.MaxChanges > 8 {
			return nil, nil, fmt.Errorf("max_changes must be between 0 and 8")
		}
		query.Set("max_changes", fmt.Sprint(*in.MaxChanges))
	}
	if in.MaxTransferDistanceMetres != nil {
		if *in.MaxTransferDistanceMetres < 0 || *in.MaxTransferDistanceMetres > 10000 {
			return nil, nil, fmt.Errorf("max_transfer_distance_metres must be between 0 and 10000")
		}
		query.Set("max_transfer_distance_metres", fmt.Sprint(*in.MaxTransferDistanceMetres))
	}
	if in.MaxJourneyDurationMinutes != nil {
		if *in.MaxJourneyDurationMinutes < 1 || *in.MaxJourneyDurationMinutes > 1440 {
			return nil, nil, fmt.Errorf("max_journey_duration_minutes must be between 1 and 1440")
		}
		query.Set("max_journey_duration_minutes", fmt.Sprint(*in.MaxJourneyDurationMinutes))
	}
	if in.FareAge != nil {
		if *in.FareAge < 0 || *in.FareAge > 120 {
			return nil, nil, fmt.Errorf("fare_age must be between 0 and 120")
		}
		query.Set("fare_age", fmt.Sprint(*in.FareAge))
	}
	if in.IncludeFares != nil {
		query.Set("include_fares", fmt.Sprint(*in.IncludeFares))
	}
	for k, v := range path {
		if len(v) > 512 || strings.ContainsAny(v, "\r\n") {
			return nil, nil, fmt.Errorf("%s is invalid or too long", k)
		}
	}
	return path, query, nil
}

type toolDefinition struct {
	name, op, desc   string
	fields, required []string
}

func registerTools(server *mcp.Server, query queryFunc) {
	definitions := []toolDefinition{
		{"stops_search", "stops.search", "Find stops by name or ID. Provide country when known (GB for the UK). Use Rail for railway stations. Check names and longitude,latitude before choosing among similar results.", []string{"name", "country", "transport_type", "view"}, []string{"name"}},
		{"stop_get", "stops.get", "Get a stop by identifier.", []string{"id", "view"}, []string{"id"}},
		{"stop_departures", "stops.departures", "Get upcoming departures using a stop ID from stops_search. Use compact view for short results.", []string{"id", "count", "datetime", "view"}, []string{"id"}},
		{"stop_arrivals", "stops.arrivals", "Get upcoming arrivals at a stop.", []string{"id", "count", "datetime", "view"}, []string{"id"}},
		{"service_get", "services.get", "Get a transport service by identifier.", []string{"id", "view"}, []string{"id"}},
		{"operator_get", "operators.get", "Get a transport operator by identifier.", []string{"id", "view"}, []string{"id"}},
		{"journey_get", "journeys.get", "Get journey details by identifier, optionally for a date.", []string{"id", "view", "path_format", "date", "realtime_only"}, []string{"id"}},
		{"realtime_journey_get", "realtime_journeys.get", "Get realtime journey details by identifier.", []string{"id", "path_format"}, []string{"id"}},
		{"stop_service_alerts", "service_alerts.stop", "Get service alerts affecting a stop.", []string{"id", "view"}, []string{"id"}},
		{"matching_service_alerts", "service_alerts.matching", "Get service alerts matching comma-separated transport identifiers.", []string{"identifiers", "view"}, []string{"identifiers"}},
		{"journey_plan", "planner.plan", "Plan a public transport journey between stop identifiers or longitude,latitude pairs. Use arrive_by instead of datetime for an arrival deadline, or exclude_journey for alternatives. Use return_datetime or return_arrive_by for a round trip (up to five plans per direction). Set order to earliest to prioritise earliest arrival, or include_fares for fare estimates. RoundTrips links zero-based outward and return indexes and includes the combined fare.", []string{"origin", "destination", "datetime", "arrive_by", "return_datetime", "return_arrive_by", "exclude_journey", "count", "order", "max_changes", "max_transfer_distance_metres", "max_journey_duration_minutes", "include_fares", "fare_age", "fare_cards", "fare_rider", "fare_media", "view"}, []string{"origin", "destination"}},
	}
	for _, d := range definitions {
		tool := &mcp.Tool{
			Name: d.name, Description: d.desc, InputSchema: inputSchema(d),
			Meta:        mcp.Meta{"securitySchemes": []any{map[string]any{"type": "oauth2", "scopes": []string{"transport:read"}}}},
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)},
		}
		mcp.AddTool[toolInput, any](server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, input toolInput) (*mcp.CallToolResult, any, error) {
			path, params, err := input.values()
			if err != nil {
				return nil, nil, err
			}
			switch d.op {
			case "stops.departures", "stops.arrivals":
				params.Set("view", "compact")
				if !params.Has("count") {
					params.Set("count", "5")
				}
			case "stops.get":
				if !params.Has("view") {
					params.Set("view", "summary")
				}
			case "journeys.get", "realtime_journeys.get":
				params.Set("path_format", "calls")
			}
			result, err := query(ctx, d.op, path, params)
			if err != nil {
				return nil, nil, fmt.Errorf("transport query failed")
			}
			return result, nil, nil
		})
	}
}

func inputSchema(d toolDefinition) map[string]any {
	props := map[string]any{}
	for _, f := range d.fields {
		switch f {
		case "id", "identifiers", "origin", "destination", "exclude_journey":
			props[f] = map[string]any{"type": "string", "minLength": 1, "maxLength": 512}
		case "fare_cards":
			props[f] = map[string]any{"type": "string", "description": "JSON array of fare card selections", "maxLength": 4096}
		case "fare_rider", "fare_media":
			props[f] = map[string]any{"type": "string"}
		case "country":
			props[f] = map[string]any{"type": "string", "pattern": "^[a-zA-Z]{2}$", "description": "Prefer this ISO two-letter country code. Results can include other countries."}
		case "name":
			props[f] = map[string]any{"type": "string", "minLength": 1, "maxLength": 200}
		case "transport_type":
			props[f] = map[string]any{"type": "array", "description": "Case-insensitive modes: " + strings.Join(stopModes, ", ") + ". For example, use [\"Rail\"] for trains. Train and railway also mean Rail.", "maxItems": 32, "items": map[string]any{"type": "string", "maxLength": 64}}
		case "view":
			var values []string
			switch d.op {
			case "stops.search", "services.get", "operators.get", "journeys.get", "service_alerts.stop", "service_alerts.matching", "planner.plan":
				values = []string{"web"}
			case "stops.get":
				values = []string{"summary", "detail"}
			case "stops.departures", "stops.arrivals":
				values = []string{"compact"}
			}
			props[f] = map[string]any{"type": "string", "enum": values}
		case "count":
			limit := 100
			if d.op == "planner.plan" {
				limit = 20
			}
			props[f] = map[string]any{"type": "integer", "minimum": 1, "maximum": limit}
		case "order":
			props[f] = map[string]any{"type": "string", "enum": []string{"recommended", "earliest"}}
		case "fare_age":
			props[f] = map[string]any{"type": "integer", "minimum": 0, "maximum": 120}
		case "max_changes":
			props[f] = map[string]any{"type": "integer", "minimum": 0, "maximum": 8}
		case "max_transfer_distance_metres":
			props[f] = map[string]any{"type": "integer", "minimum": 0, "maximum": 10000}
		case "max_journey_duration_minutes":
			props[f] = map[string]any{"type": "integer", "minimum": 1, "maximum": 1440}
		case "include_fares", "realtime_only":
			props[f] = map[string]any{"type": "boolean"}
		case "datetime", "arrive_by", "return_datetime", "return_arrive_by":
			props[f] = map[string]any{"type": "string", "format": "date-time"}
		case "date":
			props[f] = map[string]any{"type": "string", "format": "date"}
		case "path_format":
			props[f] = map[string]any{"type": "string", "enum": []string{"calls"}}
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": d.required, "additionalProperties": false}
}
