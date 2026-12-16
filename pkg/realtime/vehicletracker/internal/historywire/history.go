package historywire

//go:generate go run github.com/tinylib/msgp@v1.6.4 -file history.go -o history_gen.go -tests=false -io=false
//msgp:tuple History

// History is the structured part of a Redis vehicle history entry. The UTC
// ordering timestamp lives in the envelope, so both Go and Lua can read it.
type History struct {
	Block     string
	JourneyID string
	Progress  float64
}
