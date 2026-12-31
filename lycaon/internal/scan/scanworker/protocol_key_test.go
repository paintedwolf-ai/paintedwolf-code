package scanworker

import "testing"

func TestWorkerEngineKeyDistinguishesAdvisoryDatabase(t *testing.T) {
	base := Request{
		ID:               "lycaon-sca",
		Impl:             "osv_scalibr",
		Jobs:             2,
		AdvisoryDatabase: "/var/db/v1",
	}
	otherDB := base
	otherDB.AdvisoryDatabase = "/var/db/v2"
	defaultDB := base
	defaultDB.AdvisoryDatabase = ""

	if workerEngineKey(base) == workerEngineKey(otherDB) {
		t.Fatal("workerEngineKey aliased distinct AdvisoryDatabase paths")
	}
	if workerEngineKey(base) == workerEngineKey(defaultDB) {
		t.Fatal("workerEngineKey aliased provisioned AdvisoryDatabase with default database")
	}
}
