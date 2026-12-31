package agent

// The user lane's recording sink: one run's rows commit into the agent
// journal inside the lane's publication boundary, so the committed
// batch and its wire event land together and no device ever sees a row
// the journal has not published.

import (
	"context"

	"github.com/radch-ai/ava/backend"
)

// laneRunSink writes through the lane's journal and publishes every
// committed batch to the lane's subscribers.
type laneRunSink struct {
	lane *UserAgent
}

// commit runs one journal write under the publication lock: the write,
// the recorder's commit-boundary update, and the publication of the
// resulting batch share one section.
func (s laneRunSink) commit(write func() (*backend.JournalBatch, error), committed func()) error {
	_, err := s.lane.state.commitAndPublish(func() (*backend.JournalBatch, error) {
		batch, err := write()
		if err != nil {
			return nil, err
		}
		if committed != nil {
			committed()
		}
		return batch, nil
	})
	return err
}

// AppendRunMessages commits a started item's nonterminal rows. The
// committed rows ride the journal from here: the lane drops their text
// from the replay prefix inside the same publication boundary, so a
// mid-run snapshot never repeats what replay already delivers.
func (s laneRunSink) AppendRunMessages(ctx context.Context, runID string,
	msgs []backend.ThreadMessageDraft, committed func()) error {
	return s.commit(func() (*backend.JournalBatch, error) {
		batch, err := s.lane.journal.AppendItemMessages(ctx, s.lane.state.agentID, runID, msgs)
		if err != nil {
			return nil, err
		}
		s.lane.dropCommittedPrefix(true)
		return batch, nil
	}, committed)
}

// AppendHostMessages commits one batch of host-written subagent result
// rows into a started item's thread and hands over the named task runs
// in the same transaction, inside the lane's publication boundary; the
// committed rows ride the journal from there.
func (s laneRunSink) AppendHostMessages(ctx context.Context, runID string,
	msgs []backend.ThreadMessageDraft, tasks []backend.SubagentTask) error {
	return s.commit(func() (*backend.JournalBatch, error) {
		batch, err := s.lane.journal.AppendHostMessages(ctx, s.lane.state.agentID, runID, msgs, tasks)
		if err != nil {
			return nil, err
		}
		s.lane.dropCommittedPrefix(false)
		return batch, nil
	}, nil)
}

func (s laneRunSink) RecordToolStarted(ctx context.Context, runID, invocationID, callID, name, args string,
	committed func()) error {
	return s.commit(func() (*backend.JournalBatch, error) {
		return s.lane.journal.RecordToolStarted(ctx, s.lane.state.agentID, runID,
			invocationID, callID, name, args)
	}, committed)
}

func (s laneRunSink) RecordToolFinished(ctx context.Context, runID, invocationID, result string,
	errText *string, tasks []backend.SubagentTask, committed func()) error {
	return s.commit(func() (*backend.JournalBatch, error) {
		return s.lane.journal.RecordToolFinishedWithHandOver(ctx, s.lane.state.agentID, runID,
			invocationID, result, errText, tasks)
	}, committed)
}
