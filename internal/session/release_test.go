package session

import "testing"

func imageData(it *Item) []string {
	var out []string
	for _, p := range it.Parts {
		if p.Kind != PartText {
			out = append(out, p.DataBase64)
		}
	}
	for _, p := range it.Attachments {
		out = append(out, p.DataBase64)
	}
	return out
}

func recordBySeq(t *testing.T, recs []Record, seq int64) Record {
	t.Helper()
	for _, r := range recs {
		if r.Seq == seq {
			return r
		}
	}
	t.Fatalf("no record with seq %d", seq)
	return Record{}
}

func wantData(t *testing.T, label string, it *Item, want string) {
	t.Helper()
	data := imageData(it)
	if len(data) == 0 {
		t.Fatalf("%s: attachment parts were removed", label)
	}
	for _, d := range data {
		if d != want {
			t.Fatalf("%s: attachment data %q, want %q", label, d, want)
		}
	}
}

func TestCompactionReleasesUnreachableAttachmentBytesFromMemoryOnly(t *testing.T) {
	store, err := Create(t.TempDir(), "sess-release")
	if err != nil {
		t.Fatal(err)
	}
	const data = "QUJD"
	img := ContentPart{Kind: PartImage, MIMEType: "image/png", DataBase64: data, Filename: "a.png"}
	mustAppend := func(turn int, it Item) Record {
		t.Helper()
		rec, err := store.AppendItem(turn, "s", it)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	u1 := mustAppend(1, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "see"}, img}})
	mustAppend(1, Item{Kind: KindToolCall, CallID: "c1", ToolName: "view_attachment", Arguments: "{}"})
	r1 := mustAppend(1, Item{Kind: KindToolResult, CallID: "c1", ToolName: "view_attachment", OutputText: "ok", Attachments: []ContentPart{img}})
	u2 := mustAppend(2, Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{img}})

	kept1 := Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "[kept 1]"}, img}}
	cp1, err := store.AppendCompaction(2, "s", CompactionCheckpoint{UpToSeq: r1.Seq, Tier: "agent_plan", MaterializedItems: []Item{kept1}})
	if err != nil {
		t.Fatal(err)
	}
	if returned := cp1.Compaction.MaterializedItems[0]; imageData(&returned)[0] != data {
		t.Fatal("AppendCompaction must return the record as written")
	}

	recs := store.Records()
	wantData(t, "compacted user message", recordBySeq(t, recs, u1.Seq).Item, "")
	wantData(t, "compacted tool result", recordBySeq(t, recs, r1.Seq).Item, "")
	wantData(t, "uncompacted user message", recordBySeq(t, recs, u2.Seq).Item, data)
	wantData(t, "current checkpoint (record)", &recordBySeq(t, recs, cp1.Seq).Compaction.MaterializedItems[0], data)
	if last, _ := store.LastCompaction(); last == nil || imageData(&last.MaterializedItems[0])[0] != data {
		t.Fatal("the latest checkpoint must keep its attachments")
	}
	// The active context still carries every image the model can see.
	active := store.ActiveContext("sys")
	if len(active) != 3 {
		t.Fatalf("unexpected active context: %+v", active)
	}
	wantData(t, "active kept item", &active[1], data)
	wantData(t, "active user message", &active[2], data)
	// Attachment counts are unchanged.
	if top := store.TopLevelTranscript(); len(top) != 2 || top[0].AttachmentCount != 1 || top[1].AttachmentCount != 1 {
		t.Fatalf("attachment counts changed: %+v", top)
	}

	kept2 := Item{Kind: KindMessage, Role: RoleUser, Parts: []ContentPart{{Kind: PartText, Text: "[kept 2]"}, img}}
	cp2, err := store.AppendCompaction(2, "s", CompactionCheckpoint{UpToSeq: u2.Seq, Tier: "agent_plan", MaterializedItems: []Item{kept2}})
	if err != nil {
		t.Fatal(err)
	}
	recs = store.Records()
	wantData(t, "newly compacted user message", recordBySeq(t, recs, u2.Seq).Item, "")
	wantData(t, "superseded checkpoint", &recordBySeq(t, recs, cp1.Seq).Compaction.MaterializedItems[0], "")
	wantData(t, "current checkpoint", &recordBySeq(t, recs, cp2.Seq).Compaction.MaterializedItems[0], data)
	if active := store.ActiveContext("sys"); len(active) != 2 || imageData(&active[1])[0] != data {
		t.Fatalf("unexpected active context after the second compaction: %+v", active)
	}

	// Nothing was removed from disk: a reopened store has every attachment
	// until its next compaction.
	reopened, _, err := Open(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	recs = reopened.Records()
	wantData(t, "reopened user message", recordBySeq(t, recs, u1.Seq).Item, data)
	wantData(t, "reopened tool result", recordBySeq(t, recs, r1.Seq).Item, data)
	wantData(t, "reopened superseded checkpoint", &recordBySeq(t, recs, cp1.Seq).Compaction.MaterializedItems[0], data)

	cp3, err := reopened.AppendCompaction(2, "s", CompactionCheckpoint{UpToSeq: u2.Seq, Tier: "agent_plan", MaterializedItems: []Item{kept2}})
	if err != nil {
		t.Fatal(err)
	}
	recs = reopened.Records()
	wantData(t, "user message after the reopened store's compaction", recordBySeq(t, recs, u1.Seq).Item, "")
	wantData(t, "checkpoint superseded after reopening", &recordBySeq(t, recs, cp2.Seq).Compaction.MaterializedItems[0], "")
	wantData(t, "reopened store's current checkpoint", &recordBySeq(t, recs, cp3.Seq).Compaction.MaterializedItems[0], data)
}
