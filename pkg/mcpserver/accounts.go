package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
)

const (
	personalRead   = "personal:read"
	personalCreate = "personal:create"
	personalUpdate = "personal:update"
	personalDelete = "personal:delete"
)

type accountInput struct {
	RecordID    string         `json:"record_id,omitempty"`
	Kind        string         `json:"kind,omitempty"`
	ID          string         `json:"id,omitempty"`
	Name        string         `json:"name,omitempty"`
	Origin      string         `json:"origin,omitempty"`
	Destination string         `json:"destination,omitempty"`
	Days        []string       `json:"days,omitempty"`
	ArriveBy    string         `json:"arrive_by,omitempty"`
	ReturnAt    string         `json:"return_at,omitempty"`
	Event       ctdf.EventType `json:"event,omitempty"`
	Alerts      []string       `json:"alert_types,omitempty"`
	Stops       []string       `json:"platform_stops,omitempty"`
}

var days = []string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}

func registerAccountTools(server *mcp.Server, a *auth, dispatch func(context.Context, string, string, string, []byte) (int, []byte)) {
	type schema = map[string]any
	id := schema{"type": "string", "minLength": 1, "maxLength": 512, "description": "Exact Travigo primary identifier"}
	clock := schema{"type": "string", "pattern": "^([01][0-9]|2[0-3]):[0-5][0-9]$", "description": "Local time in HH:MM"}
	dayList := schema{"type": "array", "minItems": 1, "maxItems": 7, "uniqueItems": true, "items": schema{"type": "string", "enum": days}}
	type definition struct {
		name, desc string
		fields     schema
		required   []string
	}
	definitions := []definition{
		{"saved_list", "List my saved stops and journeys. Use id to edit or remove a save and ObjectIdentifier for transport lookups.", schema{}, nil},
		{"commutes_list", "List my regular journeys, stops, travel days and local times.", schema{}, nil},
		{"notifications_list", "List my Travigo notification subscriptions and their filters.", schema{}, nil},
		{"saved_create", "Save a stop or scheduled journey.", schema{"kind": schema{"type": "string", "enum": []string{"Stop", "Journey"}}, "id": id}, []string{"kind", "id"}},
		{"commutes_create", "Create a commute between two stops with outbound arrival and return departure times. Commutes can trigger automatic travel alerts.", schema{
			"name": schema{"type": "string", "minLength": 1, "maxLength": 80}, "origin": id, "destination": id, "days": dayList, "arrive_by": clock, "return_at": clock,
		}, []string{"name", "origin", "destination", "days", "arrive_by", "return_at"}},
		{"notifications_create", "Create a Travigo notification rule. ServiceAlertCreated requires alert_types. Live events require a Journey. Platform events also require platform_stops. Delivery depends on account notification settings.", schema{
			"kind": schema{"type": "string", "enum": []string{"Stop", "Journey", "Service"}}, "id": id, "days": dayList,
			"event":          schema{"type": "string", "enum": []string{"ServiceAlertCreated", "RealtimeJourneyCreated", "RealtimeJourneyActivelyTracked", "RealtimeJourneyPlatformSet", "RealtimeJourneyPlatformChanged", "RealtimeJourneyCancelled", "RealtimeJourneyOverlayCreated", "RealtimeJourneyLocationTextChanged", "RealtimeJourneyNextStopChanged", "RealtimeJourneyDelayed"}},
			"alert_types":    schema{"type": "array", "minItems": 1, "maxItems": len(ctdf.AllServiceAlertTypes()), "uniqueItems": true, "items": schema{"type": "string", "enum": ctdf.AllServiceAlertTypes()}},
			"platform_stops": schema{"type": "array", "minItems": 1, "maxItems": 20, "uniqueItems": true, "items": id},
		}, []string{"kind", "id", "days", "event"}},
	}
	recordID := schema{"type": "string", "pattern": "^[A-Za-z0-9_-]{1,160}$", "description": "The account record's id from the matching list tool. Never use the stop, journey or service ID here."}
	for _, d := range definitions {
		group, create := strings.CutSuffix(d.name, "_create")
		if !create {
			continue
		}
		fields := maps.Clone(d.fields)
		fields["record_id"] = recordID
		updateDesc := map[string]string{
			"saved":         "Replace a saved item with a different stop or journey. The save gets a new record ID.",
			"commutes":      "Replace a commute's stops, days, name and local times. This can change automatic alerts.",
			"notifications": "Replace a notification rule. Service alerts require alert_types. Live events require a journey and platform events require platform_stops.",
		}[group]
		definitions = append(definitions,
			definition{group + "_update", updateDesc + " Use " + group + "_list first and keep all unchanged settings.", fields, append([]string{"record_id"}, d.required...)},
			definition{group + "_delete", "Remove one entry returned by " + group + "_list. Match the requested entry by its record ID.", schema{"record_id": recordID}, []string{"record_id"}},
		)
	}
	for _, d := range definitions {
		_, action, _ := strings.Cut(d.name, "_")
		permission := map[string]string{"list": personalRead, "create": personalCreate, "update": personalUpdate, "delete": personalDelete}[action]
		read := action == "list"
		if !read {
			d.desc += " This writes directly to the signed-in account. Only call when explicitly requested."
		}
		scopes := []string{"transport:read", permission}
		input := schema{"type": "object", "properties": d.fields, "additionalProperties": false}
		if len(d.required) > 0 {
			input["required"] = d.required
		}
		tool := &mcp.Tool{Name: d.name, Description: d.desc, InputSchema: input,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: read, DestructiveHint: new(action == "update" || action == "delete"), OpenWorldHint: new(false), IdempotentHint: read || d.name == "saved_create"},
			Meta:        mcp.Meta{"securitySchemes": []any{schema{"type": "oauth2", "scopes": scopes}}}}
		mcp.AddTool[accountInput, any](server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in accountInput) (*mcp.CallToolResult, any, error) {
			owner, _ := ctx.Value(identityContextKey{}).(identity)
			if owner.subject == "" || !a.acceptsIssuer(owner.issuer) || !hasScope(owner.scope, permission) || !hasScope(owner.scope, "transport:read") {
				result := toolFailure("Reconnect Travigo to grant " + permission + ".")
				result.Meta = mcp.Meta{"mcp/www_authenticate": []string{fmt.Sprintf(`Bearer resource_metadata="%s", error="insufficient_scope", error_description="Grant %s to use this tool", scope="%s"`, a.resourceMetadataURL(), permission, strings.Join(scopes, " "))}}
				return result, nil, nil
			}
			result := runAdmitted(ctx, d.name, func(ctx context.Context) (int, *mcp.CallToolResult) {
				if read {
					status, body := dispatch(ctx, owner.subject, d.name, "", nil)
					return status, transportResult(status, body)
				}
				var body []byte
				if action != "delete" {
					var err error
					body, err = accountBody(d.name, in)
					if err != nil {
						return 400, toolFailure(err.Error())
					}
				}
				status, _ := dispatch(ctx, owner.subject, d.name, in.RecordID, body)
				switch status {
				case 200, 201:
					// A write permission alone does not grant account reads.
					return status, &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"success":true}`}}}
				case 404:
					return status, toolFailure("Account entry not found. Check the matching list for its current record ID.")
				case 409:
					if d.name == "saved_update" {
						return status, toolFailure("That stop or journey is already saved. Neither entry was changed.")
					}
					return status, toolFailure("Account limit reached.")
				case 400:
					return status, toolFailure("Travigo rejected the change. Check the details and account limits.")
				default:
					return status, toolFailure("Could not verify the result. Check your Travigo account before retrying.")
				}
			})
			return result, nil, nil
		})
	}
}

func accountBody(op string, in accountInput) ([]byte, error) {
	group, _, _ := strings.Cut(op, "_")
	if group == "commutes" {
		// The existing commute handler validates both stops, days and times.
		return json.Marshal(map[string]any{
			"name": strings.TrimSpace(in.Name), "originRef": in.Origin, "destinationRef": in.Destination,
			"daysOfWeek": in.Days, "arrivalAtDestinationTime": in.ArriveBy, "returnDepartureTime": in.ReturnAt,
		})
	}
	var values ctdf.UserNotificationSubscriptionValues
	switch in.Kind {
	case "Stop":
		if stop, err := dataaggregator.Lookup[*ctdf.Stop](query.Stop{Identifier: in.ID}); err != nil || stop == nil || stop.PrimaryIdentifier != in.ID {
			return nil, fmt.Errorf("Use a valid stop primary identifier.")
		}
		values.StopRef = in.ID
	case "Journey":
		journey, err := dataaggregator.Lookup[*ctdf.Journey](query.Journey{PrimaryIdentifier: in.ID})
		if err != nil || journey == nil || journey.PrimaryIdentifier != in.ID {
			return nil, fmt.Errorf("Use a valid journey primary identifier.")
		}
		values.JourneyRef = in.ID
		if len(in.Stops) > 0 {
			refs := journey.GetStopRefs()
			for _, stop := range in.Stops {
				if !slices.Contains(refs, stop) {
					return nil, fmt.Errorf("Choose platform stops on this journey.")
				}
			}
			values.StopRefs = in.Stops
		}
	case "Service":
		if group != "notifications" {
			return nil, fmt.Errorf("Only stops and journeys can be saved.")
		}
		if service, err := dataaggregator.Lookup[*ctdf.Service](query.Service{PrimaryIdentifier: in.ID}); err != nil || service == nil || service.PrimaryIdentifier != in.ID {
			return nil, fmt.Errorf("Use a valid service primary identifier.")
		}
		values.ServiceRef = in.ID
	default:
		return nil, fmt.Errorf("Choose a stop, journey or service.")
	}
	if group == "saved" {
		return json.Marshal(map[string]string{"Type": in.Kind, "ObjectIdentifier": in.ID})
	}
	if group != "notifications" {
		return nil, fmt.Errorf("Unsupported change.")
	}
	platform := in.Event == ctdf.EventTypeRealtimeJourneyPlatformSet || in.Event == ctdf.EventTypeRealtimeJourneyPlatformChanged
	if !in.Event.Valid() || platform != (len(in.Stops) > 0) {
		return nil, fmt.Errorf("Choose a valid event and provide stops only for platform events.")
	}
	if in.Event == ctdf.EventTypeServiceAlertCreated {
		if len(in.Alerts) == 0 {
			return nil, fmt.Errorf("Select at least one service alert type.")
		}
		values.ServiceAlertTypes = in.Alerts
	} else if in.Kind != "Journey" || len(in.Alerts) > 0 {
		return nil, fmt.Errorf("Live events require a journey and no service alert types.")
	}
	return json.Marshal(map[string]any{"eventType": in.Event, "daysOfWeek": in.Days, "values": values})
}
