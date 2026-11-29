package main

import (
	"strconv"
	"time"
)

func init() {
	BuildDate = clientBuildDateFromEpoch(BuildEpoch)
}

func clientBuildDateFromEpoch(value string) string {
	epoch, err := strconv.ParseInt(value, 10, 64)
	if err != nil || epoch <= 0 {
		return "N/A"
	}
	return time.Unix(epoch, 0).UTC().Format(time.RFC3339)
}
