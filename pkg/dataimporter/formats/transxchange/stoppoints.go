package transxchange

type StopPoint struct {
	AtcoCode          string
	StopAccessibility *StopAccessibility

	CommonName string `xml:"Descriptor>CommonName"`
}
