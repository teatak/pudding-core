package sqlitestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/store"
)

func TestSchemaReleaseContract(t *testing.T) {
	// Published fingerprints through v32 are immutable. Unpublished Studio
	// layouts 33–46 remain recognized sources, with v47 the only destination.
	releasedFingerprints := map[int]string{
		82: "9e39172711c6492d07a2210f750d74373710341c1715855d84b4270afd6e0899",
		81: "92e8016cc5860ff48ae5fa40c1a3349132c80c6ff051edc1239e2d6b46186e03",
		80: "9be85e81d56dc48767ce8c6ad6d679d8d9c73be645e63b999c88dfea42fec8fa",
		79: "9898a90beda9af1f9736e0e94f49e00fa1c09d2d6e64dafc03eba6a146be9b7e",
		77: "9898a90beda9af1f9736e0e94f49e00fa1c09d2d6e64dafc03eba6a146be9b7e",
		76: "675a3505fc084929659375de4693f6618085e6c92ce93d8fa0bef4b6287ccd66",
		75: "3aac5d0c8a7a2f25e1a764cd70d6d24e566413ffac8b32a9293a371feade19a4",
		74: "2b8fa3650c19d9f51902c72dcc6b4d9961d43376e9f5b30d99203b85da6d055b",
		73: "7de154331ff2e0cff6ae7b6294628e2cab5209f1e1c9fed6b33d4a200eed9c86",
		72: "c9b060e8d80291c76b831dd0e1d8b05adcab824daa9f99a862cd4af98d4965db",
		71: "1125edbd3e7e11541c90ce5a863de0a6fbc988a2547b00e3d55a8e49933084b2",
		70: "8d81d6abb00480df4d826bdbf9004d14e5a4cec9b6733724682ebbc6c5d94091",
		69: "dfb6ce4564422ad97ad1182000a38766c7c1c7d7edfe1a3aef5202236a013fd0",
		68: "22ce0b89c421b65ad3086db3d43079f84d9be5ca2d02f25cb39145f71055eec1",
		67: "c9ed022df9f018826738f4f9b0c14fd9540f18239c990899267c7fb700a1ffab",
		66: "9f77564db5b457a85f5cba1ff903ba6e0cd17983d147660ea724be8b833ddd01",
		65: "c9ed022df9f018826738f4f9b0c14fd9540f18239c990899267c7fb700a1ffab",
		64: "f4c7398470192e13917c140ed78506d9cf439a11e026d99859f1e65a0024cbb8",
		61: "2f00655dd94ca5c1ad84a0545295750c5f71f0052e8323f83ef4d2ee67b367fd",
		62: "e4c48b36c823a1b719adb65f6315675c0231aeb5db0ca32c5574ea6488237481",
		63: "b5a09a5cd98c63b74e6d431acc786bbc137dff99de1485f029d379e2a24b1cc7",
		60: "cfa764cd19f0b2d115cb5db7cfdd71b2f53f6d28fe410c36f5a0f6ce431127aa",
		59: "dea06d6c25d997893bd609f95872c481a49aa66592b093ba035f944b612a3b5c",
		58: "6499bdbe39b71ce4e59d25286a9f94dfc9f8428df966e54d9548fdcbed58c737",
		57: "bba368c4caff812bc0253c64634d86c8bf4ab46961dd0417a4a4f2d99ad07847",
		56: "591be4ac149662e9d0e4e562c748afb8bfcb280570f3a43ee5b9775e2cf236d4", // Data-only: version existing assistant appearance configurations.
		55: "591be4ac149662e9d0e4e562c748afb8bfcb280570f3a43ee5b9775e2cf236d4", // Data-only: replace Christmas red with warm apricot.
		54: "591be4ac149662e9d0e4e562c748afb8bfcb280570f3a43ee5b9775e2cf236d4",
		53: "1ec2adc050939bc3b8026c93374f4396e52334f2fc98162c356a85fe55a79f0f", // Data-only: split classic mask from assistant body.
		52: "1ec2adc050939bc3b8026c93374f4396e52334f2fc98162c356a85fe55a79f0f",
		51: "56be6e95a5cae30592a45fb62baf43e0a5ba840a497b42786a82be983fcc82ee",
		50: "d9418cae6c56d61bd5c7117f86b61f250b399eff5c425699f289114f19dbc38c",
		49: "42d041a5317f529f2b6aad78fdee661e1dea1a9069fcbc5a9ac6ee9f71ca81a7",
		48: "e37feda284e160a061c98287c7978d610fa7453217b35f22e08089376b5626d4",
		47: "4b0251cf9b9ea456b4b051cce0ef71c05912ba45445edce66fd6cafcc6d59317", // Withdrawn experiment: same canonical layout as v46.
		46: "4b0251cf9b9ea456b4b051cce0ef71c05912ba45445edce66fd6cafcc6d59317",
		45: "876bbae46aabf9cfe082c3f7fdd063b2a55fa2c9c4e708454559a458f4ce106c",
		44: "56b3ae2f6ba13df9dfe4ed2ff024748299458cc2be346b280fc7d317e2d7f897", // Repair skipped Page edit tables; the canonical schema is unchanged.
		43: "56b3ae2f6ba13df9dfe4ed2ff024748299458cc2be346b280fc7d317e2d7f897",
		42: "511c62986235e2974808665a359ac9c9275952897f51069e107a889ca16aef0c",
		41: "292fe8ba61b7cf7a1f15d47af1f029403749d3162d918aeff5a0cf44772cf97a",
		40: "3b56701abaee68d57c3ca56e8adb724e872dececfa6443407b1b9cc9756214e6",
		39: "054017d2e390bbc3483527e4efef6f7ac5606559abccc2231ac1634fe8137fbf",
		38: "dbd5d613660b2abb102c65e73b34f57a72d4e3791e30b113665696a46c6c618b", // Data-only: discard calibration made by the replaced estimator.
		37: "dbd5d613660b2abb102c65e73b34f57a72d4e3791e30b113665696a46c6c618b", // Data-only: remove host business roles.
		36: "dbd5d613660b2abb102c65e73b34f57a72d4e3791e30b113665696a46c6c618b",
		35: "f5647248b57335b5486ed6e27370759919749439de8c21835434465a53162c01",
		34: "984efae9f95365ab410a01bf77d50e9bf63f79068b6a8a0e16fd32401c73177f",
		33: "a7cde7c8f483471668ad9a170c066558b81eaab1728577ec1ff94dd5d872f8ff",
		32: "e89fd064345411d6b8d6947009bda701329112aa8e0f3a8a1b01a4ed0307de9b",
		31: "b70659b40a732d87da806d040d3b3aa10359406e53ff3581fec9b3534fa5c24c",
		30: "31bbcfea63185381096cb5643a99656070a850aea7fd58b8e8d51190f5928840",
		26: "6e83d15eb674cfbadd22e77499b0ecacfcbae9b565879301ea82ace00ac4b22d",
		25: "ba66df667b2b2de48b92bd6cedd2fb23c76d8934fa3ef7fbf0ec06567d4b19bf",
		// v24 repairs the early v23 layout; the canonical schema is unchanged.
		24: "03c3bff523a3b796998107413c902cb92b70b1af57792f8cbb9c4fca46f25c28",
		23: "03c3bff523a3b796998107413c902cb92b70b1af57792f8cbb9c4fca46f25c28",
		1:  "8c5dc7392f4b5bdc77a1edb38c193789a24a1292defa9bf99b1effd96fbaea3d",
		2:  "e48dbb97a116c7dd69130b48d3dcc6eae8bc5e628ff27ca586e70f7000e1e0c4",
		3:  "c996914be5b56acc17bd448f3e8d498405ce9392d79248f14550fb1bb46829f1",
		4:  "e38283316dd223f2f94183fcd94122e36e5d1ec39d5db578744846055391af59",
		5:  "76313b2ba7212b51e772206fa1877c4471a084f787b244096108f242e856ca3f",
		6:  "ba7c7608f0c8e450cf193174b80fd7701800309bee57a35b25979d0529eaa7e3",
		7:  "70e57320b3c594f4d1f6db147c78dfc21c3c2b7fda37ddc970c999c8d3a9dd07",
		8:  "ba7c7608f0c8e450cf193174b80fd7701800309bee57a35b25979d0529eaa7e3",
		9:  "ba7c7608f0c8e450cf193174b80fd7701800309bee57a35b25979d0529eaa7e3",
		10: "6af6b54cb36da3f00c3d37a334040cd2611688218439afbedd6e567362540e7a",
		11: "393fa5bed1711a7383d4a9d538a18a0a0322d54bdd52cae94e9a664252fe7d95",
		12: "8f28c4af75aeafedf3fe75f9d0dd4b064acbc6040330260e74836d57469c5b80",
		13: "19ae784ea197314f139a5836cd172a6d3c2ca2e3c0f717d69eccf595d25fb99f",
		// 14–16 were unpublished intermediate layouts, consolidated into 17.
		17: "f3ec9cc37e5c136e2170a13f02f13c9c4984fb9e83bba154f245ac9798dd89c3",
		18: "ebf8a68ae4799a117f114a3c86e3471c64eb5b2fe1096efbadb6771592c004af",
		19: "e64d2cd9818e1f55e2209ed26a3146b57b266dfe9ae5ab39a877ae3bf94fd4aa",
		20: "b210b07dc8c4b385bf13b4784e1aa5586a9587bc5cae6469c3ff94ad3445eee5",
		21: "6b860abc8222fef85194c14a6bfe0a009393b5ca7033357f36417000da1591d4",
		22: "d890c2f2b6b03faa62f5f2cbf6e0f5c2341fc97bb919bbcaa27f1d8a050a539b",
	}
	want, ok := releasedFingerprints[currentSchemaVersion]
	if !ok {
		t.Fatalf("schema v%d has no released fingerprint", currentSchemaVersion)
	}
	got := fmt.Sprintf("%x", sha256.Sum256([]byte(store.SchemaSQL)))
	if got != want {
		t.Fatalf("schema.sql changed without a new schema version: got %s, want %s", got, want)
	}
	for version := range releasedFingerprints {
		if !supportedSchemaVersion(version) {
			t.Fatalf("schema v%d has no migration", version)
		}
	}
	for version := range schemaMigrations {
		if releasedFingerprints[version] == "" || version <= baselineSchemaVersion || version > currentSchemaVersion {
			t.Fatalf("migration v%d has no supported destination", version)
		}
	}
}

func TestOutputIndexStartsEmptyOnUpgrade(t *testing.T) {
	ctx := context.Background()
	st, path := openTestStore(t)
	createTestSession(t, st, "sess_index")
	write := func(db *Store, id string) {
		beginTestTurn(t, db, "sess_index", id, "msg_"+id, "cm_"+id)
		if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: id, Status: store.TurnCompleted, AssistantParts: []store.ContentPart{{Type: store.ContentPartText, Text: "[file](/tmp/file.md)"}}}); err != nil {
			t.Fatal(err)
		}
	}
	write(st, "old")
	if _, err := st.db.Exec("DROP TABLE output_messages; DROP TABLE output_turns; PRAGMA user_version=80"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	write(db, "new")
	page, err := db.ListOutputTurns(ctx, "sess_index", "", 5)
	if err != nil || len(page.Turns) != 1 || page.Turns[0].ID != "new" {
		t.Fatalf("upgrade outputs = %+v, %v", page, err)
	}
	history, err := db.ListTurnsPage(ctx, "sess_index", "", 5)
	if err != nil || len(history.Turns) != 2 {
		t.Fatalf("upgrade history = %+v, %v", history, err)
	}
}

func TestMigrateLastTurnUsage(t *testing.T) {
	ctx := context.Background()
	st, path := openTestStore(t)
	providers := []string{"local_agent:antigravity", "local_agent:codex", "api"}
	for _, p := range providers {
		createTestSession(t, st, p)
		_, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: p, TurnID: "turn-" + p, Provider: p, ClientMessageID: "send", UserMessageID: "msg-" + p, UserText: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = st.RecordSessionUsage(ctx, p, store.UsageRecordInput{Provider: p, InputCachedTokens: 100, OutputReasoningTokens: 7}); err != nil {
			t.Fatal(err)
		}
		if _, err = st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "turn-" + p, Status: store.TurnCompleted}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.Exec("DROP TABLE turn_usage; PRAGMA user_version=72"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	for _, p := range providers {
		u, err := reopened.SessionUsage(ctx, p)
		if err != nil || u.CumulativeTotalTokens() != 107 {
			t.Fatalf("migrated session %s: %+v, %v", p, u, err)
		}
		if p == "local_agent:antigravity" {
			if u.LastTurnUsage == nil || *u.LastTurnUsage != (store.TurnTokenUsage{InputCachedTokens: 100, OutputReasoningTokens: 7}) {
				t.Fatalf("lost recorded ACP turn: %+v", u.LastTurnUsage)
			}
		} else if u.LastTurnUsage != nil {
			t.Fatalf("single request became a turn total: %+v", u.LastTurnUsage)
		}
	}
}

func TestMigrateTurnRoleUsage(t *testing.T) {
	ctx := t.Context()
	st, path := openTestStore(t)
	const sid = "usage"
	createTestSession(t, st, sid)
	beginTestTurn(t, st, sid, "old", "old-user", "old-send")
	if _, err := st.RecordSessionUsage(ctx, sid, store.UsageRecordInput{TurnID: "old", InputUncachedTokens: 25}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "old", Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("DROP TABLE turn_role_usage; PRAGMA user_version=76"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	migrated, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()

	const tid = "handoff"
	if _, err := migrated.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: tid, Provider: "main", Model: "plan",
		ClientMessageID: "handoff-send", UserMessageID: "handoff-user", UserText: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := migrated.MarkTurnHandoff(ctx, tid, "worker", "work"); err != nil {
		t.Fatal(err)
	}
	got, err := migrated.SessionUsage(ctx, sid)
	if err != nil || got.LastTurnUsage == nil || *got.LastTurnUsage != (store.TurnTokenUsage{InputUncachedTokens: 25}) ||
		len(got.LastTurnRoleUsage) != 0 || got.CumulativeTotalTokens() != 25 || got.RequestCount != 1 {
		t.Fatalf("running handoff changed the historical turn: %+v, %v", got, err)
	}
	for _, in := range []store.UsageRecordInput{
		{TurnID: tid, TurnRole: store.TurnUsagePlanner, Provider: "main", Model: "plan"},
		{TurnID: tid, AccountingOnly: true, InputUncachedTokens: 1, InputCachedTokens: 2, CacheCreationTokens: 3, OutputContentTokens: 4, OutputReasoningTokens: 5},
	} {
		if _, err := migrated.RecordSessionUsage(ctx, sid, in); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := migrated.FinishTurn(ctx, store.FinishTurnInput{TurnID: tid, Status: store.TurnFailed}); err != nil {
		t.Fatal(err)
	}
	if err := migrated.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err = reopened.SessionUsage(ctx, sid)
	want := store.TurnTokenUsage{InputUncachedTokens: 1, InputCachedTokens: 2, CacheCreationTokens: 3, OutputContentTokens: 4, OutputReasoningTokens: 5}
	if err != nil || got.LastTurnUsage == nil || *got.LastTurnUsage != want || len(got.LastTurnRoleUsage) != 3 ||
		got.CumulativeTotalTokens() != 40 || got.RequestCount != 3 {
		t.Fatalf("reopened handoff usage: %+v, %v", got, err)
	}
	planner, executor, other := got.LastTurnRoleUsage[0], got.LastTurnRoleUsage[1], got.LastTurnRoleUsage[2]
	if planner.Role != store.TurnUsagePlanner || planner.Provider != "main" || planner.Model != "plan" ||
		planner.Tokens == nil || *planner.Tokens != (store.TurnTokenUsage{}) {
		t.Fatalf("explicit zero report missing: %+v", planner)
	}
	if executor.Role != store.TurnUsageExecutor || executor.Provider != "worker" || executor.Model != "work" || executor.Tokens != nil {
		t.Fatalf("missing executor report treated as measured: %+v", executor)
	}
	if other.Role != store.TurnUsageOther || other.Tokens == nil || *other.Tokens != want {
		t.Fatalf("unassigned recorded usage lost: %+v", other)
	}

	const unreported = "unreported"
	beginTestTurn(t, reopened, sid, unreported, "unreported-user", "unreported-send")
	if _, err := reopened.FinishTurn(ctx, store.FinishTurnInput{TurnID: unreported, Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	got, err = reopened.SessionUsage(ctx, sid)
	if err != nil || got.LastTurnUsage != nil || len(got.LastTurnRoleUsage) != 0 || got.CumulativeTotalTokens() != 40 {
		t.Fatalf("later turn inherited handoff usage: %+v, %v", got, err)
	}
}

func TestMigrateCompactedContextUsage(t *testing.T) {
	ctx := context.Background()
	st, path := openTestStore(t)
	cases := []struct {
		id          string
		summaryTime int64
		invalidated bool
	}{
		{"no-summary", 0, false},
		{"compacted-after-usage", 20, true},
		{"usage-after-compaction", 5, false},
	}
	for _, tc := range cases {
		createTestSession(t, st, tc.id)
		if _, err := st.RecordSessionUsage(ctx, tc.id, store.UsageRecordInput{Provider: "api", Model: "model", EstimatedInputTokens: 80, InputUncachedTokens: 100, OutputContentTokens: 5}); err != nil {
			t.Fatal(err)
		}
		if tc.summaryTime > 0 {
			if _, err := st.AppendCompactSummary(ctx, store.AppendCompactSummaryInput{
				SessionID: tc.id, TurnID: "turn-" + tc.id, MessageID: "summary-" + tc.id, ClientMessageID: "compact", Text: "summary",
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.db.Exec(`UPDATE messages SET created_at=? WHERE session_id=?`, tc.summaryTime, tc.id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := st.db.Exec(`UPDATE session_usage SET updated_at=10;
		ALTER TABLE session_usage DROP COLUMN context_usage_invalidated; PRAGMA user_version=73`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	for _, tc := range cases {
		u, err := reopened.SessionUsage(ctx, tc.id)
		if err != nil || u.ContextUsageInvalidated != tc.invalidated || u.RequestCount != 1 || u.CumulativeTotalTokens() != 105 ||
			u.LastProvider != "api" || u.LastModel != "model" || u.LastInputTokens() != 100 || u.LastOutputTokens() != 5 {
			t.Fatalf("migration must preserve accounting and invalidate only stale context (%s): %+v, %v", tc.id, u, err)
		}
		wantEstimate := 80
		if tc.invalidated {
			wantEstimate = 0
		}
		if u.LastEstimatedInputTokens != wantEstimate {
			t.Fatalf("summary calibration must be discarded, normal calibration preserved (%s): %+v", tc.id, u)
		}
	}
}

func TestOpenCreatesVersionedSchema(t *testing.T) {
	st, _ := openTestStore(t)
	version, err := schemaVersion(st.db)
	if err != nil {
		t.Fatal(err)
	}
	if version != currentSchemaVersion {
		t.Fatalf("schema version = %d, want %d", version, currentSchemaVersion)
	}
}

func TestSessionApprovalModeMigrationAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "approval.db")
	db := openMigrationTestDB(t, path)
	if err := createCurrentSchema(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE sessions DROP COLUMN approval_mode;
		INSERT INTO projects(id,approval_mode,created_at,updated_at) VALUES ('p','full',1,1),('q','ask',1,1);
		INSERT INTO sessions(id,project_id,provider,model,created_at,updated_at,last_activity_at,archived_at) VALUES
		('a','p','test','m',1,1,1,0),('b','p','test','m',1,1,1,0),('archived','q','test','m',1,1,1,2),('standalone','','test','m',1,1,1,0);
		PRAGMA user_version=68;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	check := func(st *Store, id string, want store.ApprovalMode) {
		t.Helper()
		sess, err := scanSession(st.db.QueryRowContext(ctx, "SELECT "+sessionSelectColumnsAliasS+" FROM sessions s WHERE s.id=?", id))
		if err != nil || sess.ApprovalMode != want {
			t.Fatalf("%s: want %s, got %+v, %v", id, want, sess, err)
		}
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	check(st, "a", store.ApprovalFull)
	check(st, "b", store.ApprovalFull)
	check(st, "archived", store.ApprovalAsk)
	check(st, "standalone", store.ApprovalAuto)
	if err := st.CreateSession(ctx, &store.Session{ID: "new", ProjectID: "p", Provider: "test", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateChildSession(ctx, "a", &store.Session{ID: "child", Provider: "test", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	check(st, "child", store.ApprovalFull)
	reviewer := store.ApprovalModel{Enabled: true, Provider: "mock", Model: "safety"}
	if _, err := st.UpdateSession(ctx, "a", store.SessionUpdate{ApprovalModel: &reviewer}); err != nil {
		t.Fatal(err)
	}
	ask := store.ApprovalAsk
	if _, err := st.UpdateSession(ctx, "a", store.SessionUpdate{ApprovalMode: &ask}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	check(st, "new", store.ApprovalAuto)
	check(st, "a", store.ApprovalAsk)
	check(st, "child", store.ApprovalAsk)
	check(st, "b", store.ApprovalFull)
	for _, id := range []string{"a", "child"} {
		s, err := st.GetSession(ctx, id)
		if err != nil || s.ApprovalModel == nil || *s.ApprovalModel != reviewer {
			t.Fatalf("reviewer after restart for %s: %+v, %v", id, s, err)
		}
	}
	if s, err := st.GetSession(ctx, "b"); err != nil || s.ApprovalModel != nil {
		t.Fatalf("sibling conversation: %+v, %v", s, err)
	}
	clear := store.SessionUpdate{ApprovalModel: &store.ApprovalModel{Enabled: true}}
	if _, err := st.UpdateSession(ctx, "child", clear); err != store.ErrInvalidSessionRelation {
		t.Fatalf("child changed reviewer: %v", err)
	}
	if _, err := st.UpdateSession(ctx, "a", clear); err != nil {
		t.Fatal(err)
	}
	if s, err := st.GetSession(ctx, "child"); err != nil || s.ApprovalModel == nil || *s.ApprovalModel != *clear.ApprovalModel {
		t.Fatalf("inherited selection not cleared: %+v, %v", s, err)
	}
}

func TestCodexAccountMigration(t *testing.T) {
	ctx := t.Context()
	st, path := openTestStore(t)
	const provider = "local_agent:codex"
	if err := st.CreateSession(ctx, &store.Session{ID: "chat", Provider: provider, Model: "main", ExecutionModel: &store.ExecutionModel{Provider: provider, Model: "work", Disabled: true}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old", "new"} {
		if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "chat", TurnID: id, UserMessageID: "msg-" + id, ClientMessageID: "client-" + id, UserText: "hello", Provider: provider, Model: "main", ModelConfig: []byte(fmt.Sprintf(`{"localAgent":{"accountID":"%s"},"execution":{"provider":"local_agent:codex","config":{"localAgent":{"accountID":"work-%s"}}}}`, id, id))}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: id, Status: store.TurnCompleted}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.Exec("ALTER TABLE sessions DROP COLUMN codex_account_id; PRAGMA user_version=81"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, err := db.GetSession(ctx, "chat")
	if err != nil || got.CodexAccountID != "new" || got.ExecutionModel == nil || got.ExecutionModel.CodexAccountID != "work-new" || !got.ExecutionModel.Disabled || got.ExecutionModel.Model != "work" {
		t.Fatalf("binding after upgrade: %+v %v", got, err)
	}
	if m, err := db.GetMessage(ctx, "chat", "msg-old"); err != nil || m.Text != "hello" {
		t.Fatal("history changed")
	}
}

func TestHandoffSchemaMigration(t *testing.T) {
	executor := &store.ExecutionModel{Provider: "mock", Model: "work"}
	for _, tc := range []struct {
		source int
		setup  string
		model  *store.ExecutionModel
		tokens string
	}{
		{75, "ALTER TABLE sessions DROP COLUMN execution_model; DROP TABLE turn_role_usage", nil, "0"},
		{76, "DROP TABLE turn_role_usage", executor, "0"},
		{77, "", executor, "42"},
		{79, "ALTER TABLE sessions DROP COLUMN approval_model", executor, "42"},
	} {
		t.Run(fmt.Sprintf("v%d", tc.source), func(t *testing.T) {
			ctx := t.Context()
			st, path := openTestStore(t)
			const provider = "local_agent:codex"
			if err := st.CreateSession(ctx, &store.Session{ID: "chat", Provider: provider, Model: "plan", ExecutionModel: tc.model}); err != nil {
				t.Fatal(err)
			}
			if err := st.PutLocalAgentState(ctx, &store.LocalAgentState{
				SessionID: "chat", Provider: provider, AccountID: "A", AgentSessionID: "private-thread",
			}); err != nil {
				t.Fatal(err)
			}
			beginTestTurn(t, st, "chat", "turn", "msg", "send")
			if _, err := st.RecordSessionUsage(ctx, "chat", store.UsageRecordInput{
				TurnID: "turn", TurnRole: store.TurnUsageExecutor, Provider: executor.Provider, Model: executor.Model, InputUncachedTokens: 42,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "turn", Status: store.TurnCompleted}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.db.Exec(tc.setup + fmt.Sprintf("; PRAGMA user_version=%d", tc.source)); err != nil {
				t.Fatal(err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			migrated, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer migrated.Close()
			assertWorkspaceMigrationValue(t, migrated.db, "PRAGMA user_version", fmt.Sprint(currentSchemaVersion))
			assertWorkspaceMigrationValue(t, migrated.db, "SELECT execution_model FROM sessions WHERE id='chat'", encodeSessionModel(tc.model))
			assertWorkspaceMigrationValue(t, migrated.db, "SELECT approval_model FROM sessions WHERE id='chat'", "null")
			assertWorkspaceMigrationValue(t, migrated.db, "SELECT coalesce(sum(input_uncached_tokens),0) FROM turn_role_usage WHERE turn_id='turn' AND role='executor'", tc.tokens)
			if state, err := migrated.GetLocalAgentState(ctx, "chat", provider, "A"); err != nil || state.AgentSessionID != "private-thread" {
				t.Fatalf("private thread: %+v, %v", state, err)
			}
			if msg, err := migrated.GetMessage(ctx, "chat", "msg"); err != nil || msg.Text != "hello" {
				t.Fatalf("Pudding history: %+v, %v", msg, err)
			}
		})
	}
}

func TestLocalAgentThreadsSurviveMigrationAndSwitching(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agents.db")
	db := openMigrationTestDB(t, path)
	if err := createCurrentSchema(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE agy_conversations;
 DROP TABLE local_agent_sessions;
 CREATE TABLE local_agent_sessions(session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE, state TEXT NOT NULL);
 INSERT INTO sessions(id,provider,model,created_at,updated_at,last_activity_at) VALUES('chat','local_agent:antigravity','m',1,1,1);
 INSERT INTO local_agent_sessions VALUES ('chat','{"sessionID":"chat","agentSessionID":"original-agy","lastTurnID":"agy-turn"}');
 PRAGMA user_version=69;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"A", "B"} {
		if err := st.PutLocalAgentState(ctx, &store.LocalAgentState{SessionID: "chat", Provider: "local_agent:codex", AccountID: id, AgentSessionID: "codex-" + id, LastTurnID: "turn-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, tc := range []struct{ provider, account, thread, cursor string }{
		{"local_agent:antigravity", "", "original-agy", "agy-turn"},
		{"local_agent:codex", "A", "codex-A", "turn-A"},
		{"local_agent:codex", "B", "codex-B", "turn-B"},
	} {
		state, err := st.GetLocalAgentState(ctx, "chat", tc.provider, tc.account)
		if err != nil || state.AgentSessionID != tc.thread || state.LastTurnID != tc.cursor {
			t.Fatalf("get %s / %s: %+v, %v", tc.provider, tc.account, state, err)
		}
	}
	if err := st.PutLocalAgentState(ctx, &store.LocalAgentState{SessionID: "chat", Provider: "local_agent:antigravity", AgentSessionID: "replacement-agy"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ArchiveSession(ctx, "chat"); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ListAgyCleanup(ctx, time.Now()); err != nil || len(ids) != 0 {
		t.Fatalf("archived chat queued for cleanup: %v, %v", ids, err)
	}
	if err := st.DeleteSession(ctx, "chat"); err != nil {
		t.Fatal(err)
	}
	ids, err := st.ListAgyCleanup(ctx, time.Now())
	if err != nil || !slices.Equal(ids, []string{"original-agy", "replacement-agy"}) {
		t.Fatalf("permanent deletion did not queue both agy contexts: %v, %v", ids, err)
	}
}

func TestOpenUnifiesAgentSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	db := openMigrationTestDB(t, path)
	if err := createCurrentSchema(db); err != nil {
		t.Fatal(err)
	}
	_, err := db.Exec(`ALTER TABLE sessions ADD COLUMN kind TEXT NOT NULL DEFAULT 'chat';
INSERT INTO sessions (id, kind, provider, model, created_at, updated_at, last_activity_at) VALUES
('bound','legacy_agent','mock','m',1,1,1), ('external','agent','','',1,1,1);
INSERT INTO external_agent_bindings (id, session_id, runtime_id, expires_at, credential_hash)
VALUES ('b','bound','r',0,'existing-credential');
PRAGMA user_version=66;`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	for id, want := range map[string]string{"external": "", "bound": "m"} {
		session, err := st.GetSession(ctx, id)
		if err != nil || session.Model != want {
			t.Fatalf("session %s: %+v, %v", id, session, err)
		}
	}
	binding, err := st.AgentBinding(ctx, "existing-credential")
	if err != nil || binding.SessionID != "bound" {
		t.Fatalf("existing binding: %+v, %v", binding, err)
	}
}

func TestOpenAfterExperimentWithdrawal(t *testing.T) {
	for _, version := range []int{46, 47} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pudding.db")
			st, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			createTestSession(t, st, "sess_withdrawal")
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			db := openMigrationTestDB(t, path)
			if version == 47 {
				// Reproduce an existing experimental database without loading its code.
				if _, err := db.Exec(`CREATE TABLE tool_memo_contexts (
					session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
					revision INTEGER NOT NULL, data TEXT NOT NULL);
					INSERT INTO tool_memo_contexts VALUES ('sess_withdrawal', 1, '{"retained":true}');`); err != nil {
					t.Fatal(err)
				}
			}
			if err := setSchemaVersion(db, version); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if got, err := schemaVersion(reopened.db); err != nil || got != currentSchemaVersion {
				t.Fatalf("reopened schema = %d, err = %v", got, err)
			}
			var sessions, tables int
			if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = 'sess_withdrawal'`).Scan(&sessions); err != nil || sessions != 1 {
				t.Fatalf("session retained = %d, err = %v", sessions, err)
			}
			if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'tool_memo_contexts'`).Scan(&tables); err != nil {
				t.Fatal(err)
			}
			if version == 46 && tables != 0 {
				t.Fatal("upgrade recreated the withdrawn experimental table")
			}
			if version == 47 {
				var data string
				if err := reopened.db.QueryRow(`SELECT data FROM tool_memo_contexts WHERE session_id = 'sess_withdrawal'`).Scan(&data); err != nil || data != `{"retained":true}` {
					t.Fatalf("experimental data retained = %q, err = %v", data, err)
				}
			}
		})
	}
}

func TestOpenMigratesVersionTenComputerAppGrants(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	createTestSession(t, st, "sess_v10")
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`
		DROP TABLE computer_app_grants;
		PRAGMA user_version = 10;
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.GrantComputerApp(context.Background(), "sess_v10", "com.example.Calculator"); err != nil {
		t.Fatal(err)
	}
	if granted, err := reopened.HasComputerAppGrant(context.Background(), "sess_v10", "com.example.Calculator"); err != nil || !granted {
		t.Fatalf("migrated Computer Use grant: granted=%v err=%v", granted, err)
	}
}

func TestOpenMigratesVersionElevenTurnFileReplaySnapshots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	createTestSession(t, st, "sess_v11")
	beginTestTurn(t, st, "sess_v11", "turn_v11", "msg_v11", "client_v11")
	if _, err := st.FinishTurn(context.Background(), store.FinishTurnInput{
		TurnID: "turn_v11", Status: store.TurnCompleted,
		FileChanges: []store.TurnFileChangeInput{{RootPath: "/tmp/project", Path: "old.txt", Kind: store.FileChangeAdded, NewContent: "old"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`
		DROP TABLE turn_file_change_states;
		ALTER TABLE turn_file_changes DROP COLUMN snapshot_version;
		ALTER TABLE turn_file_changes DROP COLUMN old_digest;
		ALTER TABLE turn_file_changes DROP COLUMN new_digest;
		ALTER TABLE turn_file_changes DROP COLUMN old_mode;
		ALTER TABLE turn_file_changes DROP COLUMN new_mode;
		ALTER TABLE turn_file_changes DROP COLUMN old_type;
		ALTER TABLE turn_file_changes DROP COLUMN new_type;
		ALTER TABLE turn_file_changes DROP COLUMN old_binary;
		ALTER TABLE turn_file_changes DROP COLUMN new_binary;
		ALTER TABLE turn_file_changes DROP COLUMN old_data;
		ALTER TABLE turn_file_changes DROP COLUMN new_data;
		PRAGMA user_version = 11;
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	turn, err := reopened.GetConversationTurn(context.Background(), "sess_v11", "turn_v11")
	if err != nil || len(turn.FileChanges) != 1 {
		t.Fatalf("migrated turn=%+v err=%v", turn, err)
	}
	if turn.FileChangeState != store.TurnFileChangesApplied || turn.FileChanges[0].Reversible {
		t.Fatalf("migrated state=%q change=%+v", turn.FileChangeState, turn.FileChanges[0])
	}
}

func TestOpenMigratesVersionTwelveSessionCalibration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	createTestSession(t, st, "sess_v12")
	if _, err := st.RecordSessionUsage(context.Background(), "sess_v12", store.UsageRecordInput{InputUncachedTokens: 42}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`
		ALTER TABLE session_usage DROP COLUMN last_provider;
		ALTER TABLE session_usage DROP COLUMN last_model;
		ALTER TABLE session_usage DROP COLUMN last_estimated_input_tokens;
		CREATE TABLE usage_calibrations (
			provider TEXT NOT NULL,
			model TEXT NOT NULL,
			sample_count INTEGER NOT NULL DEFAULT 0,
			input_ratio_ewma REAL NOT NULL DEFAULT 1,
			last_estimated_input_tokens INTEGER NOT NULL DEFAULT 0,
			last_actual_input_tokens INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY(provider,model)
		);
		PRAGMA user_version = 12;
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	usage, err := reopened.SessionUsage(context.Background(), "sess_v12")
	if err != nil {
		t.Fatal(err)
	}
	if usage.LastInputTokens() != 42 || usage.LastProvider != "" || usage.LastModel != "" || usage.LastEstimatedInputTokens != 0 {
		t.Fatalf("migrated session usage = %+v", usage)
	}
	var calibrationTables int
	if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='usage_calibrations'`).Scan(&calibrationTables); err != nil {
		t.Fatal(err)
	}
	if calibrationTables != 0 {
		t.Fatalf("obsolete usage_calibrations table count = %d", calibrationTables)
	}
}

func TestOpenMigratesVersionThreeBrowserHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`
		DROP INDEX browser_history_visited_at;
		DROP TABLE browser_history;
		PRAGMA user_version = 3;
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	version, err := schemaVersion(reopened.db)
	if err != nil || version != currentSchemaVersion {
		t.Fatalf("schema version=%d err=%v", version, err)
	}
	entries, err := reopened.ListBrowserHistory(context.Background(), "", 20)
	if err != nil || len(entries) != 0 {
		t.Fatalf("browser history migration failed: entries=%+v err=%v", entries, err)
	}
}

func TestOpenMigratesVersionFourToSessionCalibration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`
		DROP TABLE IF EXISTS usage_calibrations;
		PRAGMA user_version = 4;
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	version, err := schemaVersion(reopened.db)
	if err != nil || version != currentSchemaVersion {
		t.Fatalf("schema version = %d err=%v, want %d", version, err, currentSchemaVersion)
	}
	var calibrationTables int
	if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='usage_calibrations'`).Scan(&calibrationTables); err != nil {
		t.Fatal(err)
	}
	if calibrationTables != 0 {
		t.Fatalf("obsolete usage_calibrations table count = %d", calibrationTables)
	}
	for _, column := range []string{"last_provider", "last_model", "last_estimated_input_tokens"} {
		columns, err := tableColumns(reopened.db, "session_usage")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := columns[column]; !ok {
			t.Fatalf("session_usage missing %s", column)
		}
	}
}

func TestOpenMigratesVersionFiveFileChangeOrigins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`
		ALTER TABLE turn_file_changes DROP COLUMN origin;
		PRAGMA user_version = 5;
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	version, err := schemaVersion(reopened.db)
	if err != nil || version != currentSchemaVersion {
		t.Fatalf("schema version = %d err=%v, want %d", version, err, currentSchemaVersion)
	}
	var defaultOrigin string
	if err := reopened.db.QueryRow(`
		SELECT dflt_value
		FROM pragma_table_info('turn_file_changes')
		WHERE name = 'origin'
	`).Scan(&defaultOrigin); err != nil {
		t.Fatal(err)
	}
	if defaultOrigin != "'structured'" {
		t.Fatalf("origin default = %q, want 'structured'", defaultOrigin)
	}
}

func TestOpenMigratesVersionSevenRemovesProjectAppBindings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	project := &store.Project{ID: "proj_v6", Name: "Existing project"}
	if err := st.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, &store.Session{ID: "sess_v6", ProjectID: project.ID, Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := schemaMigrations[7](tx); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.Exec(`
		INSERT INTO project_app_bindings(
			id,project_id,app_id,connection_id,resource_type,resource_id,resource_name,metadata,is_primary,created_at,updated_at
		) VALUES('binding_v7','proj_v6','github','github-main','repository','99','teatak/pudding-core','{}',1,1,1);
		PRAGMA user_version = 7;
	`); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	version, err := schemaVersion(reopened.db)
	if err != nil || version != currentSchemaVersion {
		t.Fatalf("schema version = %d err=%v, want %d", version, err, currentSchemaVersion)
	}
	if _, err := reopened.GetProject(ctx, project.ID); err != nil {
		t.Fatalf("existing project lost during migration: %v", err)
	}
	if _, err := reopened.GetSession(ctx, "sess_v6"); err != nil {
		t.Fatalf("existing session lost during migration: %v", err)
	}
	var tableCount int
	if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='project_app_bindings'`).Scan(&tableCount); err != nil {
		t.Fatal(err)
	}
	if tableCount != 0 {
		t.Fatal("project_app_bindings table still exists")
	}
	backups, err := filepath.Glob(path + ".backup-v7-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("migration backups = %v err=%v, want one", backups, err)
	}
}

func TestOpenMigratesVersionEightRemovedBuiltinLoadedAppIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := st.CreateSession(ctx, &store.Session{
		ID: "sess_removed_apps", Title: "legacy apps", Provider: "mock", Model: "mock",
		LoadedPluginIDs: []string{"project-files", "source-control", "code-intelligence", "browser"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`PRAGMA user_version = 8`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	session, err := reopened.GetSession(ctx, "sess_removed_apps")
	if err != nil {
		t.Fatal(err)
	}
	if len(session.LoadedPluginIDs) != 1 || session.LoadedPluginIDs[0] != "browser" {
		t.Fatalf("loaded App ids after migration = %v", session.LoadedPluginIDs)
	}
}

func TestOpenStampsUnversionedCurrentSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(context.Background(), &store.Session{
		ID: "sess_baseline", Title: "baseline", Provider: "mock", Model: "mock",
		LoadedPluginIDs: []string{"project-files", "source-control", "code-intelligence", "browser"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	version, err := schemaVersion(reopened.db)
	if err != nil {
		t.Fatal(err)
	}
	if version != currentSchemaVersion {
		t.Fatalf("schema version = %d, want %d", version, currentSchemaVersion)
	}
	session, err := reopened.GetSession(context.Background(), "sess_baseline")
	if err != nil {
		t.Fatal(err)
	}
	if session.Title != "baseline" {
		t.Fatalf("session changed while stamping baseline: %+v", session)
	}
	if len(session.LoadedPluginIDs) != 1 || session.LoadedPluginIDs[0] != "browser" {
		t.Fatalf("loaded App ids after unversioned migration = %v", session.LoadedPluginIDs)
	}
}

func TestOpenMigratesVersionOneFileChangesTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_v1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`
		DROP TABLE IF EXISTS usage_calibrations;
		DROP TABLE turn_file_changes;
		DROP TABLE IF EXISTS library_recent_opens;
		DROP TABLE canvas_items;
		DROP TABLE IF EXISTS canvas_closed_items;
		DROP TABLE canvas_saved_items;
		CREATE TABLE canvas_items (
			id TEXT PRIMARY KEY, canvas_id TEXT NOT NULL DEFAULT 'default', source_session_id TEXT NOT NULL DEFAULT '',
			created_by_session_id TEXT NOT NULL DEFAULT '', updated_by_session_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '', item_json TEXT NOT NULL, window_json TEXT NOT NULL DEFAULT '', visible INTEGER NOT NULL DEFAULT 1,
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
		);
		CREATE INDEX canvas_items_canvas_visible_updated ON canvas_items(canvas_id,visible,updated_at DESC);
		CREATE TABLE canvas_closed_items (
			id TEXT PRIMARY KEY, source_item_id TEXT NOT NULL UNIQUE, actor_session_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '', item_json TEXT NOT NULL, window_json TEXT NOT NULL DEFAULT '', closed_at INTEGER NOT NULL,
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
		);
		CREATE INDEX canvas_closed_items_closed_at ON canvas_closed_items(closed_at DESC);
		PRAGMA user_version = 1;
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.GetSession(context.Background(), "sess_v1"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='turn_file_changes'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("turn_file_changes table count = %d", count)
	}
}

func TestOpenMigratesLegacyCanvasDataWithoutLosingOrphans(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_keep", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`
		DROP TABLE IF EXISTS usage_calibrations;
		DROP TABLE IF EXISTS library_recent_opens;
		DROP TABLE canvas_items;
		DROP TABLE IF EXISTS canvas_closed_items;
		DROP TABLE canvas_saved_items;
		CREATE TABLE canvas_items (
			id TEXT PRIMARY KEY, canvas_id TEXT NOT NULL DEFAULT 'default', source_session_id TEXT NOT NULL DEFAULT '',
			created_by_session_id TEXT NOT NULL DEFAULT '', updated_by_session_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '', item_json TEXT NOT NULL, window_json TEXT NOT NULL DEFAULT '', visible INTEGER NOT NULL DEFAULT 1,
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
		);
		CREATE INDEX canvas_items_canvas_visible_updated ON canvas_items(canvas_id,visible,updated_at DESC);
		CREATE TABLE canvas_closed_items (
			id TEXT PRIMARY KEY, source_item_id TEXT NOT NULL UNIQUE, actor_session_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '', item_json TEXT NOT NULL, window_json TEXT NOT NULL DEFAULT '', closed_at INTEGER NOT NULL,
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
		);
		CREATE INDEX canvas_closed_items_closed_at ON canvas_closed_items(closed_at DESC);
		INSERT INTO canvas_items(id,source_session_id,kind,title,item_json,created_at,updated_at) VALUES
			('active_keep','sess_keep','markdown','Keep','{}',1,2),
			('active_orphan','sess_deleted','markdown','Orphan','{}',3,4);
		INSERT INTO canvas_closed_items(id,source_item_id,actor_session_id,kind,title,item_json,closed_at,created_at,updated_at) VALUES
			('closed_keep','old_keep','sess_keep','markdown','Closed keep','{}',5,5,5),
			('closed_orphan','old_orphan','sess_deleted','markdown','Closed orphan','{}',6,6,6);
		PRAGMA user_version = 2;
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	active, err := reopened.ListStudioMounts(context.Background(), "sess_keep")
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 2 {
		t.Fatalf("migrated canvases missing: %+v", active)
	}
	assertConvertedCanvasesContain(t, path, "active_keep", "old_keep", "active_orphan", "legacy_closed_closed_orphan")

}

func TestOpenRejectsUnsupportedUnversionedSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	db := openMigrationTestDB(t, path)
	if _, err := db.Exec(`CREATE TABLE sessions (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if st != nil {
		_ = st.Close()
	}
	if !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("Open error = %v, want ErrUnsupportedSchema", err)
	}
}

func TestOpenRejectsNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	db := openMigrationTestDB(t, path)
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if st != nil {
		_ = st.Close()
	}
	if !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("Open error = %v, want ErrSchemaTooNew", err)
	}
}

func TestSchemaMigrationRollsBackVersionAndChanges(t *testing.T) {
	st, _ := openTestStore(t)
	wantErr := errors.New("stop migration")
	err := runSchemaMigration(st.db, 2, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE migration_probe (id TEXT PRIMARY KEY)`); err != nil {
			return err
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("migration error = %v, want %v", err, wantErr)
	}
	version, err := schemaVersion(st.db)
	if err != nil {
		t.Fatal(err)
	}
	if version != currentSchemaVersion {
		t.Fatalf("schema version after rollback = %d", version)
	}
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='migration_probe'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("failed migration left schema changes behind")
	}
}

func TestBackupDatabaseBeforeMigrationPreservesData(t *testing.T) {
	st, path := openTestStore(t)
	createTestSession(t, st, "sess_backup")
	if _, err := backupDatabaseBeforeMigration(st.db, path, currentSchemaVersion); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(fmt.Sprintf("%s.backup-v%d-*", path, currentSchemaVersion))
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 1 {
		t.Fatalf("migration backups = %v, want one", backups)
	}
	db := openMigrationTestDB(t, backups[0])
	defer db.Close()
	var title string
	if err := db.QueryRow(`SELECT title FROM sessions WHERE id='sess_backup'`).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if title != "sess_backup" {
		t.Fatalf("backup session title = %q", title)
	}
}

func TestOpenCleansOldBackupsAfterMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	createDistinctMigrationBackups(t, st.db, path, 7, 3)
	backups := migrationBackupFiles(t, path)
	if len(backups) != 3 {
		t.Fatalf("migration backups = %v, want three", backups)
	}
	latestV7 := backups[len(backups)-1]
	unrelated := path + ".backup-vx-not-a-migration-backup"
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db := openMigrationTestDB(t, path)
	useV24CanvasFixture(t, db)
	if _, err := db.Exec(`PRAGMA user_version = 8`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	backups = migrationBackupFiles(t, path)
	if len(backups) != 2 || !strings.Contains(filepath.Base(backups[0]), ".backup-v7-") || !strings.Contains(filepath.Base(backups[1]), ".backup-v8-") {
		t.Fatalf("migration backups after cleanup = %v, want latest backup of v7 and v8", backups)
	}
	if backups[0] != latestV7 {
		t.Fatalf("retained v7 backup = %s, want newest %s", backups[0], latestV7)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated backup-like file was removed: %v", err)
	}
}

func TestOpenDoesNotCleanBackupsWithoutMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	createDistinctMigrationBackups(t, st.db, path, currentSchemaVersion, 2)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	backups := migrationBackupFiles(t, path)
	if len(backups) != 2 {
		t.Fatalf("migration backups without migration = %v, want two", backups)
	}
}

func TestCleanupMigrationBackupsDoesNotDeleteWithoutKeepBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	createDistinctMigrationBackups(t, st.db, path, currentSchemaVersion, 2)
	if err := cleanupMigrationBackups(path, path+".backup-v9-missing"); err == nil {
		t.Fatal("cleanup without the keep backup succeeded")
	}
	backups := migrationBackupFiles(t, path)
	if len(backups) != 2 {
		t.Fatalf("migration backups after rejected cleanup = %v, want two", backups)
	}
}

// Backup names use the wall clock, which Windows advances in timer ticks;
// consecutive backups within one tick would share a name.
func createDistinctMigrationBackups(t *testing.T, db *sql.DB, path string, version, count int) {
	t.Helper()
	previous := ""
	for i := 0; i < count; i++ {
		for previous != "" && strings.HasSuffix(previous, time.Now().UTC().Format("20060102T150405.000000000Z")) {
			time.Sleep(time.Millisecond)
		}
		backup, err := backupDatabaseBeforeMigration(db, path, version)
		if err != nil {
			t.Fatal(err)
		}
		previous = backup
	}
}

func migrationBackupFiles(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	backups := make([]string, 0)
	for _, entry := range entries {
		if _, ok := migrationBackupTimestamp(filepath.Base(path), entry.Name()); ok {
			backups = append(backups, filepath.Join(filepath.Dir(path), entry.Name()))
		}
	}
	return backups
}

func openMigrationTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", path+"?_foreign_keys=on&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestWireEstimateMigrationDiscardsOnlyOldCalibration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pudding.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	useLegacySheetFixture(t, st.db)
	createTestSession(t, st, "wire-estimate")
	_, err = st.RecordSessionUsage(context.Background(), "wire-estimate", store.UsageRecordInput{Provider: "profile", Model: "model", EstimatedInputTokens: 437703, InputUncachedTokens: 212, InputCachedTokens: 562816, OutputContentTokens: 989, OutputReasoningTokens: 487})
	if err != nil {
		t.Fatal(err)
	}
	if err = setSchemaVersion(st.db, 37); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.SessionUsage(context.Background(), "wire-estimate")
	if err != nil {
		t.Fatal(err)
	}
	if got.LastEstimatedInputTokens != 0 || got.LastInputTokens() != 563028 || got.LastOutputTokens() != 1476 || got.CumulativeTotalTokens() != 564504 || got.RequestCount != 1 {
		t.Fatalf("migration changed actual usage: %+v", got)
	}
	// A new request replaces calibration, and reopening must not reset it again.
	_, err = st.RecordSessionUsage(context.Background(), "wire-estimate", store.UsageRecordInput{Provider: "profile", Model: "model", EstimatedInputTokens: 500, InputUncachedTokens: 600})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got, err = st.SessionUsage(context.Background(), "wire-estimate")
	if err != nil {
		t.Fatal(err)
	}
	if got.LastEstimatedInputTokens != 500 || got.CumulativeInputTokens() != 563628 {
		t.Fatalf("new calibration lost on restart: %+v", got)
	}
}

func TestWireEstimateMigrationRollsBackOnFailure(t *testing.T) {
	st, _ := openTestStore(t)
	createTestSession(t, st, "wire-estimate-rollback")
	_, err := st.RecordSessionUsage(context.Background(), "wire-estimate-rollback", store.UsageRecordInput{EstimatedInputTokens: 100, InputUncachedTokens: 150})
	if err != nil {
		t.Fatal(err)
	}
	if err = setSchemaVersion(st.db, 37); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("after reset")
	err = runSchemaMigration(st.db, 38, func(tx *sql.Tx) error {
		if err := migrateWireEstimates(tx); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	got, err := st.SessionUsage(context.Background(), "wire-estimate-rollback")
	if err != nil {
		t.Fatal(err)
	}
	version, _ := schemaVersion(st.db)
	if got.LastEstimatedInputTokens != 100 || version != 37 {
		t.Fatalf("failed migration was committed: usage=%+v version=%d", got, version)
	}
}
