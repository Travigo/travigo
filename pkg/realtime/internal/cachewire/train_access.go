package cachewire

import (
	"github.com/tinylib/msgp/msgp"
	"github.com/travigo/travigo/pkg/ctdf"
)

// TrainAccess is shared by the realtime queue, journey details and rail
// caches. Keep the original 31-field tuple byte for byte unless the profile
// needs the extra fields. In that case use a pair of the two existing tuples.
type TrainAccess struct {
	base  Accessibility
	extra *StopAccess
}

func PackTrainAccess(v *ctdf.AccessibilityProfile) *TrainAccess {
	if v == nil {
		return nil
	}
	a := &TrainAccess{base: Accessibility(*v)}
	p := &a.base
	// Realtime payloads follow the JSON conversion for invalid UTF-8.
	for _, status := range []*ctdf.AccessibilityStatus{
		&p.MobilityImpairedAccess, &p.WheelchairAccess, &p.StepFreeAccess,
		&p.LiftFreeAccess, &p.EscalatorFreeAccess, &p.ServicesUsuallyAccessible,
		&p.LowFloor, &p.Ramp, &p.Hoist, &p.AssistanceAvailable, &p.AudioInformation,
		&p.AudioForHearingImpaired, &p.VisualInformation, &p.VisualForVisuallyImpaired,
		&p.TactileGuidance, &p.LargePrintInformation, &p.GuideDogsAllowed, &p.AutomaticDoors,
	} {
		*status = ctdf.AccessibilityStatus(Text(string(*status)))
	}
	for _, s := range []*string{
		&p.AssistanceAvailabilityCondition, &p.AssistanceRequired, &p.AssistedBoardingLocation,
		&p.BoardingHeight, &p.PlatformGap, &p.AccessAreaWidth, &p.AccessAreaHeight,
		&p.WheelchairTurningCircle, &p.Note, &p.InformationURL,
	} {
		*s = Text(*s)
	}
	if p.HasStopAccess() {
		extra := p.StopAccess()
		extra.AssistanceOperatorRef = Text(extra.AssistanceOperatorRef)
		extra.AssistanceBookingPhoneNumber = Text(extra.AssistanceBookingPhoneNumber)
		extra.HighFloor = ctdf.AccessibilityStatus(Text(string(extra.HighFloor)))
		extra.HoistOperatingRadius = Text(extra.HoistOperatingRadius)
		extra.RampBearingCapacity = Text(extra.RampBearingCapacity)
		extra.SuitableFor = trainStrings(extra.SuitableFor)
		for i := range extra.AssistanceTimes {
			day := &extra.AssistanceTimes[i]
			day.Days = trainStrings(day.Days)
			day.BankHolidays = trainStrings(day.BankHolidays)
			for j := range day.Timebands {
				band := &day.Timebands[j]
				band.StartTime = Text(band.StartTime)
				band.EndTime = Text(band.EndTime)
			}
		}
		a.extra = &extra
	}
	return a
}

func trainStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = Text(s)
	}
	return out
}

func (a *TrainAccess) Profile() *ctdf.AccessibilityProfile {
	if a == nil {
		return nil
	}
	p := a.base
	if a.extra != nil {
		p.ApplyStopAccess(a.extra)
	}
	return (*ctdf.AccessibilityProfile)(&p)
}

func (a *TrainAccess) MarshalMsg(b []byte) ([]byte, error) {
	if a.extra == nil {
		return a.base.MarshalMsg(b)
	}
	b = msgp.AppendArrayHeader(b, 2)
	b, err := a.base.MarshalMsg(b)
	if err != nil {
		return nil, err
	}
	return a.extra.MarshalMsg(b)
}

func (a *TrainAccess) UnmarshalMsg(b []byte) ([]byte, error) {
	n, rest, err := msgp.ReadArrayHeaderBytes(b)
	if err != nil {
		return nil, err
	}
	*a = TrainAccess{}
	if n != 2 {
		return a.base.UnmarshalMsg(b)
	}
	rest, err = a.base.UnmarshalMsg(rest)
	if err != nil {
		return nil, err
	}
	a.extra = new(StopAccess)
	return a.extra.UnmarshalMsg(rest)
}

func (a *TrainAccess) Msgsize() int {
	size := a.base.Msgsize()
	if a.extra != nil {
		size += msgp.ArrayHeaderSize + a.extra.Msgsize()
	}
	return size
}
