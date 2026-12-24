package demodata

import _ "embed"

const (
	FocusSampleName      = "gcp-focus-sample.csv"
	FocusDailySampleName = "gcp-focus-daily-sample.csv"
)

//go:embed gcp-focus-sample.csv
var FocusSampleCSV []byte

// FocusDailySampleCSV is a synthetic 42-day series with one spike, for anomaly detection.
//
//go:embed gcp-focus-daily-sample.csv
var FocusDailySampleCSV []byte
