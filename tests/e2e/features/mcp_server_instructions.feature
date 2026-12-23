@wip @story-pv20o7-1
Feature: An MCP server tells every connecting AI how to use it
  As a service built on WeOS
  I want to hand my MCP server standing instructions
  So that an AI with no memory of this instance starts every conversation knowing what to do

  An AI that connects over MCP is handed the server's tools and nothing else. It learns what
  the instance is for only by trying things, and a conversation that ends takes that learning
  with it. MCP already carries the answer — a server may send instructions when a client opens
  a conversation — and WeOS sends none, on any of its three servers.

  A configurer cannot add them. Configurers run after the server is built, and the text has to
  be known before that, so the seam is a start-up registry a service writes to as it registers
  its presets and tools. Every server is built in one place, so one registry serves the local
  transport, the network transport and the in-app assistant alike.

  Two properties matter more than the happy path. The first is that a service which registers
  nothing is unchanged: the opening answer carries no instructions at all, rather than an empty
  string or a stray blank line, because every WeOS service that exists today registers none and
  none of them should see a difference. The second is that the text is one per process: it is
  settled when the server is built, so it cannot be varied by caller, and two people connecting
  to the same instance are told the same thing. A contract that let the text differ per caller
  would invite an implementation that reads the database on every handshake.

  The blank-text rules are here because joining blocks is where this goes subtly wrong. A block
  that is blank must leave no trace in what the client is given — not a blank line between two
  real blocks, and not a trailing one — and a service whose only registered text is blank is a
  service that registered nothing.

  What a client does with the instructions is not WeOS's to assert and no scenario below claims
  it. These scenarios end where the protocol does: at what the server hands over.

  Scenario: Instructions a service registered reach an AI connecting over the network
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the service registers these standing instructions at start-up:
      """
      Call "alerts_due" at the start of a conversation and run each check it names.
      """
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    When "ops@harborlegal.example" opens an MCP conversation with the instance
    Then they are given these standing instructions:
      """
      Call "alerts_due" at the start of a conversation and run each check it names.
      """

  Scenario: Instructions reach an AI attached over the local transport
    Given the service registers these standing instructions at start-up:
      """
      Call "alerts_due" at the start of a conversation and run each check it names.
      """
    And an MCP client attached to the store over the local stdio transport
    When it opens a conversation with the server
    Then it is given these standing instructions:
      """
      Call "alerts_due" at the start of a conversation and run each check it names.
      """

  Scenario: A service that registers nothing leaves the opening answer as it was
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the service registers no standing instructions
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    When "ops@harborlegal.example" opens an MCP conversation with the instance
    And they list the server's tools
    Then they are given no standing instructions
    And the listing includes "resource_get"

  Scenario: Two registered blocks are given in the order they were registered
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the service registers these standing instructions at start-up:
      """
      Call "alerts_due" at the start of a conversation and run each check it names.
      """
    And the service then registers these standing instructions:
      """
      Record the outcome of every check with "alert_record_check".
      """
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    When "ops@harborlegal.example" opens an MCP conversation with the instance
    Then the standing instructions they are given hold both blocks
    And the block registered first comes before the block registered second
    And the two blocks are separated by one blank line

  Scenario: Instruction text that is blank leaves no trace in what the client is given
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the service registers these standing instructions at start-up:
      """
      Call "alerts_due" at the start of a conversation and run each check it names.
      """
    And the service then registers standing instructions that are blank
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    When "ops@harborlegal.example" opens an MCP conversation with the instance
    Then they are given these standing instructions:
      """
      Call "alerts_due" at the start of a conversation and run each check it names.
      """
    And the standing instructions they are given end with no blank line

  Scenario: A service whose only registered text is blank gives the client none
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the service registers standing instructions that are blank
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    When "ops@harborlegal.example" opens an MCP conversation with the instance
    Then they are given no standing instructions

  Scenario: Everyone who connects is given the same standing instructions
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the service registers these standing instructions at start-up:
      """
      Call "alerts_due" at the start of a conversation and run each check it names.
      """
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" also belongs to "Harbor Legal"
    When each of them opens an MCP conversation with the instance
    Then "ops@harborlegal.example" is given the standing instructions the service registered
    And "counsel@harborlegal.example" is given the same standing instructions
