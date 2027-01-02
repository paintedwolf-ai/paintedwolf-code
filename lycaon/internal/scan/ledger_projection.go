package scan

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

type ledgerRowFacts struct {
	Fingerprint string
	Level       string
	LevelRank   int64
	Kind        string
	RuleID      string
	Message     string
	URI         string
	StartLine   int64
	AdvisoryIDs string
	HintCode    string
	FindingJSON string
}

func ledgerFactsFor(finding api.SecurityFinding) (ledgerRowFacts, error) {
	raw, err := literaljson.Marshal(finding)
	if err != nil {
		return ledgerRowFacts{}, err
	}
	level := finding.Level
	switch level {
	case api.FindingLevelCritical, api.FindingLevelHigh, api.FindingLevelMedium,
		api.FindingLevelLow, api.FindingLevelInfo, api.FindingLevelUnknown:
	case "":
		level = api.FindingLevelUnknown
	default:
		return ledgerRowFacts{}, fmt.Errorf("finding %q has unknown severity level %q", finding.RuleID, level)
	}
	uri, line := primaryLocation(finding)
	facts := ledgerRowFacts{
		Fingerprint: FindingIdentity(finding),
		Level:       string(level),
		LevelRank:   int64(api.FindingLevelRank(level)),
		RuleID:      finding.RuleID,
		Message:     finding.Message,
		URI:         uri,
		StartLine:   int64(line),
		FindingJSON: string(raw),
	}
	if props := finding.Properties; props != nil && props.Lycaon != nil {
		facts.Kind = string(props.Lycaon.Kind)
		facts.HintCode = props.Lycaon.HintCode
		facts.AdvisoryIDs = advisoryIDIndex(props.Lycaon.Advisory)
	}
	return facts, nil
}

// advisoryIDIndex space-delimits ids on both ends so LIKE matches whole ids.
func advisoryIDIndex(advisory *api.AdvisoryRef) string {
	ids := scanfindings.AdvisoryIDs(advisory)
	if len(ids) == 0 {
		return ""
	}
	sort.Strings(ids)
	return " " + strings.Join(ids, " ") + " "
}

func projectIntroduced(ctx context.Context, qtx *db.Queries, scan *api.CodeScan, finding api.SecurityFinding, observedAt string) error {
	facts, err := ledgerFactsFor(finding)
	if err != nil {
		return err
	}
	if facts.Fingerprint == "" {
		return nil
	}
	return qtx.UpsertScanFindingLedgerIntroduced(ctx, db.UpsertScanFindingLedgerIntroducedParams{
		CanonicalPath: scan.CanonicalPath,
		ScannerID:     scan.ScannerID,
		Fingerprint:   facts.Fingerprint,
		Level:         facts.Level,
		LevelRank:     facts.LevelRank,
		Kind:          facts.Kind,
		RuleID:        facts.RuleID,
		Message:       facts.Message,
		Uri:           facts.URI,
		StartLine:     facts.StartLine,
		AdvisoryIds:   facts.AdvisoryIDs,
		HintCode:      facts.HintCode,
		ObservedAt:    observedAt,
		ScanID:        scan.ID,
		SnapshotID:    scan.SourceSnapshotID,
		FindingJson:   facts.FindingJSON,
	})
}

// projectReturned opens a finding that never left as far as any scan proved.
func projectReturned(ctx context.Context, qtx *db.Queries, scan *api.CodeScan, finding api.SecurityFinding, observedAt string) error {
	if err := qtx.ReturnScanFindingLedgerUnseen(ctx, db.ReturnScanFindingLedgerUnseenParams{
		CanonicalPath: scan.CanonicalPath, ScannerID: scan.ScannerID, Fingerprint: FindingIdentity(finding),
	}); err != nil {
		return err
	}
	return projectIntroduced(ctx, qtx, scan, finding, observedAt)
}

// projectFixed records full coverage of the finding, whether the scan covered
// everything or only the finding's files.
func projectFixed(ctx context.Context, qtx *db.Queries, scan *api.CodeScan, finding api.SecurityFinding, observedAt string) error {
	return projectAbsent(ctx, qtx, scan, finding, observedAt, api.ScanCoverageComplete)
}

func projectUnseen(ctx context.Context, qtx *db.Queries, scan *api.CodeScan, finding api.SecurityFinding, observedAt string) error {
	coverage := scan.CoverageStatus
	if coverageProvesAbsence(scan.TargetKind, coverage) {
		// The scan covered what it was given, but not all of this finding.
		coverage = api.ScanCoveragePartial
	}
	return projectAbsent(ctx, qtx, scan, finding, observedAt, coverage)
}

func projectAbsent(ctx context.Context, qtx *db.Queries, scan *api.CodeScan, finding api.SecurityFinding, observedAt string, coverage api.ScanCoverageStatus) error {
	switch scan.CoverageStatus {
	case "", api.ScanCoverageComplete, api.ScanCoverageBounded, api.ScanCoveragePartial, api.ScanCoverageUnavailable:
	default:
		return fmt.Errorf("scan ledger: unknown coverage status %q", scan.CoverageStatus)
	}
	return qtx.MarkScanFindingLedgerFixed(ctx, db.MarkScanFindingLedgerFixedParams{
		ObservedAt:     observedAt,
		ScanID:         scan.ID,
		LeftTargetKind: string(scan.TargetKind),
		LeftCoverage:   string(coverage),
		LeftExecution:  scan.ExecutionFingerprint,
		CanonicalPath:  scan.CanonicalPath,
		ScannerID:      scan.ScannerID,
		Fingerprint:    FindingIdentity(finding),
	})
}
