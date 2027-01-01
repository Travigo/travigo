package preview

import "strings"

// Description complements the headline. The graphic carries the detailed rows.
func (c Card) Description() string {
	text := strings.Join(strings.Fields(c.description()), " ")
	const limit = 160
	if r := []rune(text); len(r) > limit {
		text = string(r[:limit-1])
		if i := strings.LastIndexByte(text, ' '); i > 0 {
			text = text[:i]
		}
		return strings.TrimRight(text, ",. ") + "…"
	}
	return text
}

func (c Card) description() string {
	if c.Summary != "" {
		return c.Summary
	}
	switch c.Kind {
	case "Departures", "Arrivals":
		day := strings.TrimPrefix(c.Subtitle, c.Kind+" · ")
		if len(c.Rows) == 0 || c.Rows[0].Label == "" {
			return "No " + strings.ToLower(c.Kind) + " found for " + day + "."
		}
		r := c.Rows[0]
		direction := " to "
		if c.Kind == "Arrivals" {
			direction = " from "
		}
		trip := "the " + r.Label
		if r.Service != "" {
			trip += " " + r.Service
		}
		trip += " service"
		if r.Text != "" {
			trip += direction + short(r.Text)
		}
		switch r.Detail {
		case "Cancelled", "Delayed":
			return "On " + day + ", " + trip + " is " + strings.ToLower(r.Detail) + "."
		case "":
		default:
			trip += " (" + r.Detail + ")"
		}
		return c.Kind + " on " + day + " include " + trip + "."
	case "Service update":
		if c.Body != "" {
			return c.Body
		}
		if c.Service != "" {
			return "Check for updates on " + c.Service + "."
		}
	case "Service":
		if len(c.Rows) == 2 && c.Rows[0].Label == "From" {
			return "Example route from " + c.Rows[0].Text + " to " + c.Rows[1].Text + ". Stops may vary."
		}
	case "Operator", "Operator group":
		var names []string
		for _, r := range c.Rows {
			if r.Service != "" {
				names = append(names, r.Service)
			} else if r.Text != "" {
				names = append(names, r.Text)
			}
		}
		if len(names) > 0 {
			if c.Kind == "Operator group" {
				return "Operators include " + list(names) + "."
			}
			return "View routes and timetables for " + list(names) + "."
		}
		return "Explore services and timetables on Travigo."
	case "Journey planner":
		return "Compare journey times and changes on Travigo."
	case "Return journey":
		return "Compare outward and return journeys on Travigo."
	}
	return c.Subtitle
}

func list(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}
