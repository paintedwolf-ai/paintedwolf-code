package watch

import "testing"

func TestOwnerValidatesItsDeclaredKind(t *testing.T) {
	kinds := []OwnerKind{OwnerSession, OwnerJob, OwnerPerson, "", "unknown"}
	destinations := map[OwnerKind]string{OwnerSession: "session", OwnerJob: "job", OwnerPerson: "run"}
	for _, kind := range kinds {
		for mask := 0; mask < 8; mask++ {
			session, job, person := mask&1 != 0, mask&2 != 0, mask&4 != 0
			o := Owner{Kind: kind, ProjectID: " project "}
			if session {
				o.SessionID = " session "
			}
			if job {
				o.WorkerJobID = " job "
			}
			if person {
				o.OwnerPersonID = " person "
			}
			o = o.Normalized()
			var want bool
			switch kind {
			case OwnerSession:
				want = session && !job && !person
			case OwnerJob:
				want = session && job && !person
			case OwnerPerson:
				want = !session && !job
			}
			if err := o.Validate(); (err == nil) != want {
				t.Errorf("kind %q session=%v job=%v person=%v: Validate() = %v, want valid %v", kind, session, job, person, err, want)
			}
			if o.Kind != kind {
				t.Errorf("kind %q: normalization changed the kind to %q", kind, o.Kind)
			}
			if want, ok := destinations[kind]; ok && o.Destination() != want {
				t.Errorf("kind %q: destination %q, want %q", kind, o.Destination(), want)
			}
		}
	}
	for _, job := range []string{"", " ", "job"} {
		o := ScopeOwner("project", "session", job)
		if err := o.Validate(); err != nil {
			t.Errorf("scope owner for job %q is invalid: %v", job, err)
		}
	}
}
