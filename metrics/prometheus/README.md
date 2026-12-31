# Prometheus collection

Start the node with `--metrics --prometheus` to serve `/metrics`. The Prometheus
Go client gathers node metrics alongside its default Go and process collectors.
Kaia publishes a snapshot every three seconds. Each scrape during that interval
reads the same snapshot.

Node series use the `klaytn_` prefix and gauge type. Integer counters
can decrease or reset. Meters publish a one-minute exponential moving average
updated every five seconds. Timers publish sampled durations in nanoseconds as
a mean and six percentile gauges. A hybrid timer publishes a duration rate and
an interval maximum. Sampled histograms first appear after an observation and
publish the final entry in reservoir heap order.
