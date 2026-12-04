@epic-wm-56nzax @story-wm-56nzax-5
Feature: Memory consolidation calls the model outside its write batch
  As an operator running WeOS on SQLite
  I want memory consolidation to call the model outside the batch that holds the single writer
  So that a request's projection is never abandoned at the dispatch timeout

  Background:
    Given a clean WeOS instance backed by a file-based SQLite database
    And the "memory" preset is installed
    And consolidation is running with a scripted fact extractor

  Scenario: A write made during a slow model call still reaches the read model
    Given projection dispatch is abandoned after 2 seconds
    And the fact extractor takes 20 seconds to answer
    And consolidation is inside the model call for a note
    When I create a "project" named "Client onboarding"
    Then the create succeeds
    And the project "Client onboarding" is listed while the model call is unanswered
    And no dispatch-timeout error is logged for that create

  Scenario: A note is still consolidated into a fact after a slow model call
    Given the fact extractor answers with the fact "Akeem bases PRs on the v3 branch"
    And the fact extractor takes 20 seconds to answer
    And a note recording "Akeem opened three PRs against v3 today" is awaiting consolidation
    When consolidation finishes that episode
    Then exactly one fact states "Akeem bases PRs on the v3 branch"
    And that fact records the note's event as its source
    And the "consolidation" checkpoint has advanced past the note's events

  @wip
  Scenario: An episode replayed after a crash records no second fact
    Given the fact extractor answers with the fact "Akeem bases PRs on the v3 branch"
    And a note recording "Akeem opened three PRs against v3 today" has been consolidated
    And the "consolidation" checkpoint was never advanced past that note
    When consolidation runs again from its recorded checkpoint
    Then the fact extractor has been called twice for that note
    And exactly one fact states "Akeem bases PRs on the v3 branch"

  Scenario: A model call that outruns its time limit is abandoned
    Given fact extraction is limited to 3 seconds
    And the fact extractor never answers
    And a note recording "Akeem opened three PRs against v3 today" is awaiting consolidation
    When consolidation processes that episode
    Then an extraction-timeout failure is logged for that note within 10 seconds
    And no fact is recorded from that note

  Scenario: Consolidation moves on to the next note after a call was abandoned
    Given fact extraction is limited to 3 seconds
    And the fact extractor never answers for the note "Ledger review"
    And the fact extractor answers for the note "Branch policy" with "Akeem bases PRs on the v3 branch"
    When consolidation processes both episodes
    Then exactly one fact states "Akeem bases PRs on the v3 branch"
    And the note "Ledger review" is parked for replay

  Scenario: A fact whose first write failed lands on the retry
    Given the fact extractor answers with the fact "Akeem bases PRs on the v3 branch"
    And a note recording "Akeem opened three PRs against v3 today" is awaiting consolidation
    And the first fact write for that note fails
    When consolidation processes that episode
    Then exactly one fact states "Akeem bases PRs on the v3 branch"
    And the "consolidation" checkpoint has advanced past the note's events
