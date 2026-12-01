package ai

import (
	"bytes"
	"errors"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"html"
	"strings"
)

// InferFormatRules extracts only program-owned operators; source content is
// evidence for evaluation and is never retained inside replacement templates.
func InferFormatRules(base markdown.RuleBundle, before, after []byte, mount model.MountID, entry model.EntryID) ([]model.AILearnedRule, error) {
	original, err := markdown.NewCodec(base)
	if err != nil {
		return nil, err
	}
	if _, err = original.CheckTransform(before, after); err != nil {
		return nil, err
	}
	var candidates []model.AILearnedRule
	for _, source := range []string{"<mark>", "<u>", "<span>"} {
		candidates = append(candidates, model.AILearnedRule{Source: source, Opcode: "unwrap_supported_inline_preserve_text"})
	}
	for _, source := range []string{"p", "div"} {
		candidates = append(candidates, model.AILearnedRule{Source: source, Opcode: "html_paragraph_to_native"})
	}
	for _, source := range []string{"• ", "◦ ", "‣ "} {
		candidates = append(candidates, model.AILearnedRule{Source: source, Opcode: "normalize_list_structure"})
	}
	for _, candidate := range candidates {
		if !bytes.Contains(before, []byte(candidate.Source)) {
			continue
		}
		candidate.Kind = "format"
		candidate.Version = 1
		candidate.Context = "paragraph"
		candidate.NodeKind = "docx"
		candidate.MountID = mount
		candidate.EntryID = entry
		candidate.NegativeContexts = []string{"code", "link", "resource", "table"}
		candidate.ID = hashJSON([]any{candidate.Kind, mount, entry, candidate.Source, candidate.Opcode, candidate.Context})
		if EvaluateFormatRule(base, candidate, before, after) == nil {
			return []model.AILearnedRule{candidate}, nil
		}
	}
	return nil, errors.New("no verified reusable transformation")
}

func InferPreCreateFormatRules(base markdown.RuleBundle, before, after []byte, mount model.MountID, entry model.EntryID) ([]model.AILearnedRule, error) {
	rule := verifiedFormatCandidate(mount, entry, 1, markdown.CreateListContinuation, markdown.CreateListContinuation)
	rule.Context = markdown.CreateFormatContext
	rule.ID = hashJSON([]any{rule.Kind, mount, entry, rule.Source, rule.Opcode, rule.Context})
	if EvaluateFormatRule(base, rule, before, after) == nil {
		return []model.AILearnedRule{rule}, nil
	}
	return InferFormatRules(base, before, after, mount, entry)
}

func replayLearnedCreateFormat(capture model.AICapture) *model.AIResponse {
	if !capture.PreCreate || capture.CreateFormatRuleID == "" || capture.DraftEdited ||
		capture.Failure.Cause != "unsupported_content" || capture.Failure.Outcome != "not_dispatched" {
		return nil
	}
	for _, source := range capture.Sources {
		if source.Ref != "local" || !source.Complete {
			continue
		}
		codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
		if err != nil {
			return nil
		}
		body, err := codec.ReplayCreateListContinuation(source.Body)
		if err != nil || bytes.Equal(body, source.Body) {
			return nil
		}
		span := model.AISourceRange{SourceRef: "local", End: len(source.Body)}
		return &model.AIResponse{
			SchemaVersion: "1", Kind: "convert", Assessment: "repairable",
			Summary:   "已复用通过回读验证的创建格式规则",
			Patches:   []model.AIPatch{{Range: span, BeforeSHA256: source.SHA256, Replacement: string(body)}},
			Decisions: []model.AIDecision{{Choice: "preserved", Sources: []model.AISourceRange{span}, Reason: "保留正文、代码及编号，移动代码块后的段落"}},
		}
	}
	return nil
}

func verifiedFormatCandidate(mount model.MountID, entry model.EntryID, version uint32, opcode, source string) model.AILearnedRule {
	candidate := model.AILearnedRule{
		Kind: "format", Version: version, Context: "paragraph", NodeKind: "docx",
		MountID: mount, EntryID: entry, Opcode: opcode, Source: source,
		NegativeContexts: []string{"code", "link", "resource", "table"},
	}
	candidate.ID = hashJSON([]any{candidate.Kind, mount, entry, source, opcode, candidate.Context})
	return candidate
}

func EvaluateFormatRule(base markdown.RuleBundle, rule model.AILearnedRule, before, after []byte) error {
	if err := markdown.ValidateLearnedRule(rule); err != nil {
		return err
	}
	base.ID = ""
	predecessor, err := markdown.NewCodec(base)
	if err != nil {
		return err
	}
	if rule.Opcode == markdown.CreateListContinuation {
		return evaluateCreateListContinuation(predecessor, before, after)
	}
	base.Learned = append(append([]model.AILearnedRule(nil), base.Learned...), rule)
	codec, err := markdown.NewCodec(base)
	if err != nil {
		return err
	}
	left, leftErr := codec.Encode(before)
	right, rightErr := codec.Encode(after)
	if leftErr != nil || rightErr != nil {
		// Opaque content stays immutable. Only exact replay of this single fixed
		// operator can stand in for whole-document encoding of an existing doc.
		replay, er := codec.Normalize(before)
		if er != nil || bytes.Equal(before, after) || !bytes.Equal(replay, after) {
			return errors.New("learned rule cannot reproduce opaque result byte-exact")
		}
	} else if !bytes.Equal(left, right) {
		return errors.New("learned rule does not reproduce confirmed output")
	}
	for _, value := range []string{"plain text", "中文内容😀", "value 1729", "a & b", "quoted 'value'"} {
		var input, expected string
		switch rule.Opcode {
		case "unwrap_supported_inline_preserve_text":
			input = "prefix " + rule.Source + value + "</" + strings.Trim(rule.Source, "<>") + "> suffix\n"
			expected = "prefix " + value + " suffix\n"
		case "html_paragraph_to_native":
			input = "<" + rule.Source + " style=\"color:red\">" + html.EscapeString(value) + "</" + rule.Source + ">\n"
			expected = value + "\n"
		case "normalize_list_structure":
			input = rule.Source + value + "\n"
			expected = "- " + value + "\n"
		default:
			continue
		}
		a, ea := codec.Encode([]byte(input))
		b, eb := codec.Encode([]byte(expected))
		if ea != nil || eb != nil || !bytes.Equal(a, b) {
			return errors.New("learned rule failed independent positive replay")
		}
	}
	once, err := codec.Normalize(before)
	if err != nil {
		return err
	}
	prior, priorErr := predecessor.Normalize(before)
	if priorErr == nil && bytes.Equal(prior, once) {
		return errors.New("learned operator has no attributable effect on confirmed input")
	}
	twice, err := codec.Normalize(once)
	if err != nil || !bytes.Equal(once, twice) {
		return errors.New("learned rule is not idempotent")
	}
	// Independent negatives are supplied by the program, never by the model.
	for _, sample := range []string{"`" + rule.Source + "secret 927`\n", "```html\n" + rule.Source + "secret 927\n```\n", "[resource](https://example.invalid/a)\n", "![image](opaque.png)\n", "| A | B |\n|---|---|\n| protected | 927 |\n"} {
		baseline := base
		baseline.Learned = base.Learned[:len(base.Learned)-1]
		baseline.ID = ""
		old, er := markdown.NewCodec(baseline)
		if er != nil {
			return er
		}
		a, ea := old.Normalize([]byte(sample))
		b, eb := codec.Normalize([]byte(sample))
		if ea != nil || eb != nil || !bytes.Equal(a, b) {
			return errors.New("learned rule changed a protected negative")
		}
	}
	if strings.ContainsAny(rule.Source, "\x00\r\n") {
		return errors.New("invalid reusable source")
	}
	return nil
}

func evaluateCreateListContinuation(codec *markdown.Codec, before, after []byte) error {
	replay, err := codec.ReplayCreateListContinuation(before)
	if err != nil || bytes.Equal(before, replay) {
		return errors.New("no reproducible creation-only layout repair")
	}
	proof, err := codec.CheckCreateTransform(before, after)
	if err != nil || !proof.Valid || len(proof.Losses) != 1 {
		return errors.New("creation-only layout repair did not preserve confirmed input")
	}
	left, leftErr := codec.Encode(replay)
	right, rightErr := codec.Encode(after)
	if leftErr != nil || rightErr != nil || !bytes.Equal(left, right) {
		return errors.New("creation-only layout rule cannot reproduce confirmed output")
	}
	const fenced = "1. First\n\n   ```text\n   exact code\n   ```\n\n"
	for _, value := range []string{"plain", "中文😀", "value 1729", "a & b", "[ref](https://example.invalid)"} {
		input := []byte(fenced + "   " + value + "\n1. Next\n")
		want := []byte(fenced + value + "\n\n2. Next\n")
		result, er := codec.ReplayCreateListContinuation(input)
		if er != nil || !bytes.Equal(result, want) {
			return errors.New("creation-only layout rule failed independent replay")
		}
		again, er := codec.ReplayCreateListContinuation(result)
		if er != nil || !bytes.Equal(again, result) {
			return errors.New("creation-only layout replay is not idempotent")
		}
	}
	for _, unrelated := range []string{fenced, fenced + "independent paragraph\n", "`1. inline code`\n", "| A | B |\n| --- | --- |\n| a | b |\n"} {
		result, er := codec.ReplayCreateListContinuation([]byte(unrelated))
		if er != nil || string(result) != unrelated {
			return errors.New("creation-only layout rule changed unrelated structure")
		}
	}
	return nil
}
