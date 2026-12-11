package impl

import "github.com/kaiachain/kaia/metrics"

var (
	numBidsGauge         = metrics.NewRegisteredGauge("kaiax/auction/bidpool/num/bids", nil)
	numBidRequestCounter = metrics.NewRegisteredCounter("kaiax/auction/bidpool/num/bidreqs", nil)

	edOffsetGauge = metrics.NewRegisteredGauge("kaiax/auction/edoffset", nil)
)
