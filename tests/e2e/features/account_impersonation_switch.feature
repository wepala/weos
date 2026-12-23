@wip @story-pv20o7-1
Feature: A service switches impersonation off for the whole instance
  As a service built on WeOS
  I want to take impersonation away from everyone, owners and admins included
  So that no senior role reaches a member's private records by acting as that member

  WeOS lets an owner or an admin act as a member of their account, and every protected call they
  make afterwards is answered as that member. That is useful for support and ruinous for privacy:
  a type a service declared member-private is closed to an owner reading it as themselves and open
  to the same owner reading it as its creator. A service that wants the private record to be
  private has no way today to say so.

  This is that way to say so: one setting, "ACCOUNT_IMPERSONATION", beside the two settings a
  service already uses to shape its accounts, "ACCOUNT_MODE" and "ACCOUNT_VISIBILITY". It takes
  "on" or "off" and nothing else.

  Unset means on, and that is the load-bearing default. Every WeOS service running today sets
  none of this, and none of them should see a change, so the scenarios assert that an instance
  which leaves the switch alone keeps the impersonation it has — for an admin as well as an owner,
  because the two are separately gated in the code and a fix that only covered the owner would
  look right in a demo.

  A value that is neither "on" nor "off" stops the instance from starting rather than being read
  as one of them. The reason is the whole point of the setting: a service that meant to switch
  impersonation off and typed the value wrong would otherwise run with the path wide open and
  nothing to show for the mistake. A refusal to start is loud and happens before anybody signs in.

  When the switch is off the refusal comes first, before the caller's role and before the person
  they named are looked at. So the scenarios below vary the caller — owner, admin, ordinary member
  — and vary the person named — a member of the account, a member of another account, and somebody
  with no identity on the instance at all — and assert the same answer every time, with the same
  code and nothing in it about who exists. An answer that varied would turn the refusal into a way
  of enumerating the instance's people, which is close to what impersonation was switched off to
  prevent.

  An impersonation already under way when the switch goes off is ended rather than grandfathered.
  WeOS already judges the impersonation a request carries on every protected call and already has
  a refusal for one that no longer passes, so a switched-off instance refuses the next call with
  that same code, clears the impersonation, and answers the calls after it as the person actually
  signed in. The caller is not signed out: they lose the impersonation, not their session.

  The last scenario is what all of this is for. With the account fence armed, a type declared
  member-private and impersonation off, an owner has no route to a member's private record: not
  as themselves, which member_private_record_access.feature settles, and not by acting as the
  member, which is settled here.

  The member-private rule itself is not re-specified below. Which records an owner may read, and
  the "not found" they are answered with, are member_private_record_access.feature's and stay
  there; the scenario here asserts only that acting as the member adds nothing.

  Scenario Outline: An instance that does not switch impersonation off keeps the one it has
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance <switch>
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" belongs to "Harbor Legal" as an ordinary member
    When "ops@harborlegal.example" impersonates "counsel@harborlegal.example"
    Then the requests they make afterwards are answered as "counsel@harborlegal.example"

    Examples:
      | switch                                |
      | does not set the impersonation switch |
      | sets the impersonation switch to "on" |

  Scenario: An admin still acts as a member on an instance that leaves the switch unset
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance does not set the impersonation switch
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "clerk@harborlegal.example" also belongs to "Harbor Legal" with the role "admin"
    And "counsel@harborlegal.example" belongs to "Harbor Legal" as an ordinary member
    When "clerk@harborlegal.example" impersonates "counsel@harborlegal.example"
    Then the requests they make afterwards are answered as "counsel@harborlegal.example"

  Scenario Outline: With impersonation off nobody in the account may start one
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance sets the impersonation switch to "off"
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "clerk@harborlegal.example" also belongs to "Harbor Legal" with the role "admin"
    And "assistant@harborlegal.example" and "counsel@harborlegal.example" belong to "Harbor Legal" as ordinary members
    When "<caller>" asks to impersonate "counsel@harborlegal.example"
    Then the request is refused as forbidden
    And the refusal carries the code "impersonation_disabled"
    And "<caller>" is still acting as themselves

    Examples:
      | caller                        |
      | ops@harborlegal.example       |
      | clerk@harborlegal.example     |
      | assistant@harborlegal.example |

  Scenario Outline: With impersonation off the refusal says nothing about the person named
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance sets the impersonation switch to "off"
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" belongs to "Harbor Legal" as an ordinary member
    And the account "Cedar Realty", whose owner "broker@cedarrealty.example" signs in with password "trellis-anchor-mango-9"
    When "ops@harborlegal.example" asks to impersonate "<target>"
    Then the request is refused as forbidden
    And the refusal carries the code "impersonation_disabled"
    And the refusal says nothing about whether "<target>" has an identity on the instance

    Examples:
      | target                       |
      | counsel@harborlegal.example  |
      | broker@cedarrealty.example   |
      | stranger@harborlegal.example |

  Scenario Outline: An impersonation switch set to neither on nor off stops the instance starting
    Given a WeOS instance whose impersonation switch is set to "<value>"
    When the instance is started
    Then the instance does not start
    And the failure names the impersonation switch and the value "<value>"

    Examples:
      | value    |
      | of       |
      | false    |
      | disabled |

  Scenario: An impersonation already under way is refused at the next protected call
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance does not set the impersonation switch
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" belongs to "Harbor Legal" as an ordinary member
    And "ops@harborlegal.example" impersonates "counsel@harborlegal.example"
    And the instance is restarted with the impersonation switch set to "off"
    When "ops@harborlegal.example" makes a request with the session they already held
    Then the request is refused as forbidden
    And the refusal carries the code "impersonation_target_not_member"

  Scenario: Calls after that refusal are answered as the person actually signed in
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance does not set the impersonation switch
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" belongs to "Harbor Legal" as an ordinary member
    And "ops@harborlegal.example" impersonates "counsel@harborlegal.example"
    And the instance is restarted with the impersonation switch set to "off"
    When "ops@harborlegal.example" makes a request with the session they already held
    And they make a further request with that session
    Then the further request is answered as "ops@harborlegal.example"

  Scenario: Nothing of the member's is served under an impersonation the switch has ended
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance does not set the impersonation switch
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" has a "project" named "Clinic rota" in "Harbor Legal"
    And "ops@harborlegal.example" impersonates "counsel@harborlegal.example"
    And the instance is restarted with the impersonation switch set to "off"
    When "ops@harborlegal.example" lists the projects they can see
    Then the request is refused as forbidden
    And they are not served anything belonging to "counsel@harborlegal.example"

  Scenario: An owner cannot reach a member-private record by asking to act as its creator
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance keeps every record inside an account, so the account fence is armed
    And the instance declares the type "diary" member-private
    And the instance sets the impersonation switch to "off"
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" has a "diary" named "Clinic notes" in "Harbor Legal"
    When "ops@harborlegal.example" asks to impersonate "counsel@harborlegal.example"
    Then the request is refused as forbidden
    And "ops@harborlegal.example" is still told that diary is not found
