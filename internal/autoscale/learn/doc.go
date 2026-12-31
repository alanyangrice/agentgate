// Package learn is an experiment: can a model trained on past requests
// decide which quiet conversations still count, better than a clock does?
//
// The autoscaler sizes the servers by the conversations it takes to be
// active (autoscale.Forecast), and today a conversation is active for ten
// minutes after its last request, whoever it is and whatever it did
// before. That one number moved the cost more than the choice of rule did
// (docs/autoscaling.md). This package replaces the clock with a guess,
// made from what the gateway has seen of the conversation and of the
// others, at how likely its next request is to arrive soon.
//
// Nothing here is used by the autoscaler program. It runs in the
// simulator only (go run ./cmd/scalelearn), and docs/autoscaling-ml.md has
// what it found.
package learn
