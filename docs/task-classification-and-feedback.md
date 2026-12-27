# How task classification and feedback work

This guide explains the current code in simple words. The system makes two separate decisions for each user message:

1. **Which task does this message belong to?** It may continue the current task, return to an older task, or start a new one.
2. **What does the message say about an earlier answer?** It may approve it, correct it, ask for more work, or say nothing about its quality.

Being about the same task does not mean the earlier answer was correct or wrong.

## 1. Choosing the task

A task is one piece of work, such as “build a login form.” Each task gets its own ID inside a session. Several questions and answers can share that task ID.

The system keeps the task's starting message and latest message. It checks the active task and up to 16 nearby tasks from the same session and embedding model. “Nearby” means their stored text has a similar meaning.

It checks these signals in order:

1. **A clear task switch starts a new task.** Phrases such as “new task,” “unrelated question,” “switch topics,” and “forget the previous task” take priority over similar words.
2. **A repeated message returns to its existing task.** The message is compared with each task's starting and latest messages.
3. **At least two shared meaningful words can identify a task.** Common words such as “please,” “add,” “file,” and “help” do not count. This can bring an older task back into focus.
4. **A reference to the current work can keep the active task.** Examples include “fix it,” “you forgot validation,” and “also add tests for this.” Recognized feedback such as “looks good” or “that is wrong” also stays with the active task.
5. **A clear meaning match can reuse a task.** The best similarity score must be at least `0.72` and beat the next candidate by at least `0.08`.
6. **If there is no clear match, create a new task.** The system avoids forcing an uncertain message into an existing task.

[`newTaskCue`](../internal/memory/task_classifier.go) is the phrase pattern used for step 1. It recognizes specific wording; it is not a general language model.

If retrieval already selected a task for this exact message, its saved receipt keeps that task choice during later processing. This matters when messages are processed after a delay.

Read the code: [`SelectTask`](../internal/memory/task_identity.go) applies the selection order, [`DetectTask` and `sharedTaskWords`](../internal/memory/task_classifier.go) check wording, and [`resolveTask`](../internal/store/tasks.go) loads candidate tasks and honors saved retrieval receipts.

## 2. Choosing the earlier answer

After choosing the task, the system loads up to 32 recent answer-linked turns from that task only. A newly created task has no earlier answer to give feedback on.

It normally starts with the latest answer. Named references and clear meaning matches can point to an older answer in the selected task. A bare phrase such as “fix it” stays with the latest output unless there is enough specific wording to identify another one.

This boundary prevents feedback on one task from lowering an answer from another task.

Read the code: [`previousFeedback`](../internal/store/ingest.go) loads earlier turns from the chosen task, and [`Rules.ClassifyConversation`](../internal/memory/task_classifier.go) selects the answer to target.

## 3. Understanding the feedback

The system first checks English phrase rules. Corrections are checked before positive wording, so “yes, but…” is not treated as simple approval.

| User message | Meaning | Effect on the earlier answer |
|---|---|---|
| “Looks good.” | Acceptance | Adds positive evidence, within scoring limits. |
| “That is wrong.” | Disagreement | Adds negative evidence and marks the answer as disputed. |
| “You forgot validation.” | Partial correction or repair | Marks the answer as disputed and saves the requested fix. |
| “Correction: the timeout is 30 seconds.” | Complete correction | Can create or reuse a replacement and mark the old answer as replaced. |
| “We now use PostgreSQL.” | State update | Can replace old information and record that it changed over time. |
| “I now prefer short answers.” | Preference update | Can replace the earlier preference. |
| “Also add tests for this.” | More work on the same task | Saves the follow-up relationship without lowering the earlier answer's score. |
| “Explain this.” / “Use bullet points.” / “Try again.” | Clarification, formatting, or regeneration | Does not change the earlier answer's correctness score. |

A repair request is not a complete replacement answer. Even “Correction: add validation” is treated as a partial correction because it asks for work rather than supplying the finished answer.

Read the code: [`feedbackRules`, `Rules.Classify`, and `setFeedbackAction`](../internal/memory/classifier.go) define the phrase rules and feedback actions.

## 4. Using meaning when the wording is unclear

The default semantic classifier also compares messages by meaning. An embedding is a list of numbers that lets the system compare text this way.

For unclear feedback, it compares the message with a fixed collection of 1,000 example follow-ups and 1,000 example corrections. The examples are synthetic: they were generated for this purpose.

The best example must score at least `0.82` and beat the opposite category by at least `0.06`. The message must already belong to the same task. Otherwise, the earlier rule-based decision stays in place.

This step can recognize an indirect repair request as a partial correction. It cannot invent a replacement fact. Questions, hypothetical problems, and verification requests are blocked from becoming corrections through example matching.

These scores are decision thresholds, not measured accuracy percentages.

Read the code: [`SemanticClassifier.ClassifyConversation`](../internal/memory/semantic_classifier.go) applies example matching and its safeguards. The [example collection](../internal/memory/feedbackdata/examples.json) is produced by the [example generator](../scripts/generate_feedback_examples.py).

## 5. Applying the feedback loop

The normal flow is:

1. The caller submits a complete turn: the user's message and the agent's response.
2. The turn is queued for background processing. A queue acknowledgment does not mean classification has finished.
3. Processing chooses the task and checks the user message for feedback on an earlier answer.
4. It saves the turn, task membership, and any feedback relationship.
5. Acceptance or correction updates the affected stored answer. A neutral follow-up can store its new generated answer separately.
6. Future retrieval uses the updated answer scores and status when choosing memories.

For a complete correction, replacement requires enough classification confidence and nonempty replacement text that differs from the old answer. The old answer is kept in history and marked as superseded, meaning a newer answer has replaced it.

For acceptance and corrective turns, the agent's new response is stored with the turn but is not learned as a separate generated answer. The user's words supply the feedback; the agent's response does not count as user approval or a user-supplied correction.

Read the code: [`Ingest`](../internal/store/ingest.go) submits the turn; [`enqueueTurn` and `DrainIngest`](../internal/store/async_ingest.go) queue and process it; [`record`](../internal/store/store.go) saves the turn and task membership; [`applyFeedbackTx`](../internal/store/feedback.go) updates the affected answer; and [`Retrieve`](../internal/store/retrieve.go) uses stored answers for future retrieval.

## 6. When the user gives no feedback

An ordinary stored answer gets a delayed check after the configured feedback window. If no feedback was recorded for that turn, the system may add a small amount of positive evidence. Silence is treated as a weak signal, not proof that the answer was right.

The worker waits for queued turns in that session to finish first, so a waiting correction is not mistaken for silence. If a correction arrives after silence already added positive evidence, the correction removes that earlier contribution.

Repeated silence gives smaller rewards. Positive evidence is capped per session and time window. If an answer used retrieved memory, its positive reward is reduced to one tenth. Repeated generated answers can also supply weak consistency evidence, but repetition alone cannot establish correctness.

The loop changes stored memories, scores, and answer status. It does not retrain the embedding model or automatically add user messages to the fixed example collection.

Read the code: [`Drain`, `reverse`, and `Worker`](../internal/store/feedback.go) handle delayed checks and reversal of earlier rewards. [`State.Apply` and `Rank`](../internal/memory/types.go) define evidence limits, scoring, and retrieval ranking.

## Where to read the code

- [Task selection](../internal/memory/task_identity.go) and [task phrase rules](../internal/memory/task_classifier.go).
- [Feedback phrase rules](../internal/memory/classifier.go) and [meaning-based classification](../internal/memory/semantic_classifier.go).
- [Stored task lookup](../internal/store/tasks.go) and [earlier-answer selection](../internal/store/ingest.go).
- [Turn processing](../internal/store/store.go), [feedback updates and delayed checks](../internal/store/feedback.go), and [answer scoring](../internal/memory/types.go).
- [More technical details](semantic-feedback.md).
