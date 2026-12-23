package ctdf

type Notification struct {
	EventID    string `json:"eventId,omitempty"`
	TargetUser string
	Type       NotificationType

	Title   string
	Message string
	URL     string `json:"url,omitempty"`
}

type NotificationType string

const (
	NotificationTypePush  NotificationType = "Push"
	NotificationTypeEmail NotificationType = "Email"
)
