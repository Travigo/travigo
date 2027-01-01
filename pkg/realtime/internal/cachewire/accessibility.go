package cachewire

import "github.com/travigo/travigo/pkg/ctdf"

// HasStopAccess reports whether the original 31 fields would omit data.
func (a *Accessibility) HasStopAccess() bool {
	return len(a.AssistanceTimes) > 0 || a.AssistanceOperatorRef != "" || a.AssistanceBookingPhoneNumber != "" ||
		a.HighFloor != "" || a.HoistOperatingRadius != "" || a.RampBearingCapacity != "" || len(a.SuitableFor) > 0
}

// StopAccess collects the additional fields for both stops and embedded train profiles.
func (a *Accessibility) StopAccess() StopAccess {
	extra := StopAccess{
		AssistanceOperatorRef: a.AssistanceOperatorRef, AssistanceBookingPhoneNumber: a.AssistanceBookingPhoneNumber,
		HighFloor: a.HighFloor, HoistOperatingRadius: a.HoistOperatingRadius, RampBearingCapacity: a.RampBearingCapacity,
		SuitableFor: a.SuitableFor,
	}
	for _, day := range a.AssistanceTimes {
		d := AssistanceDay{Days: day.Days, BankHolidays: day.BankHolidays}
		for _, band := range day.Timebands {
			d.Timebands = append(d.Timebands, AssistanceTimeband(band))
		}
		extra.AssistanceTimes = append(extra.AssistanceTimes, d)
	}
	return extra
}

func (a *Accessibility) ApplyStopAccess(extra *StopAccess) {
	a.AssistanceTimes = nil
	a.AssistanceOperatorRef = extra.AssistanceOperatorRef
	a.AssistanceBookingPhoneNumber = extra.AssistanceBookingPhoneNumber
	a.HighFloor = extra.HighFloor
	a.HoistOperatingRadius = extra.HoistOperatingRadius
	a.RampBearingCapacity = extra.RampBearingCapacity
	a.SuitableFor = extra.SuitableFor
	for _, day := range extra.AssistanceTimes {
		d := ctdf.AssistanceDay{Days: day.Days, BankHolidays: day.BankHolidays}
		for _, band := range day.Timebands {
			d.Timebands = append(d.Timebands, ctdf.AssistanceTimeband(band))
		}
		a.AssistanceTimes = append(a.AssistanceTimes, d)
	}
}
