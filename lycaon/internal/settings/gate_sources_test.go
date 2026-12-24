package settings

import "github.com/lycaon/lycaon/internal/testutil/gatefixture"

func emptySources() Sources {
	return Sources{
		Detections:    func(string) (DetectionSource, error) { return gatefixture.EmptyDetections{}, nil },
		Pins:          inertPins{},
		ApprovalRules: inertApprovalRules{},
	}
}
