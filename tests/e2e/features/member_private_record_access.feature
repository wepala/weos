@story-pv20o7-1
Feature: A member-private record stays its creator's, whoever runs the account
  As someone whose records a WeOS service declared member-private
  I want nobody else in my account to read one of them, however senior their role
  So that a record the product calls private is private from the account's owner too

  A preset declares a type member-private, and WeOS's own reference says such a type "stays one
  person's". A listing honours that. A read by id does not: inside the account fence an owner or
  an admin of the record's account is let through to any member's record, with a notification the
  single exception. The same role may also list, grant and revoke the permissions on it, so even
  an owner who was refused the read could grant themselves one and take it.

  That gap is what these scenarios close. Once the account fence is armed, a type declared
  member-private and a record that names a creator, a role in the account answers nothing: the
  owner and the admin get the same "not found" any other member gets today, and they can no longer
  reach the record's permissions either. Both halves are needed. Closing the read alone would leave
  the grant as a way around it, and closing the grant alone would leave the read.

  "Not found" rather than "forbidden" is deliberate and is asserted rather than assumed. A refusal
  that confirms the record exists tells the owner there is something there to ask about, which for a
  private diary is most of what they wanted to know.

  Four limits are asserted as carefully as the rule, because a change that went further than this
  would take reads away from services that rely on them. The creator still reads their own record.
  A member the creator granted a read still reads it, the owner included — and once impersonation
  is switched off, which account_impersonation_switch.feature specifies, the creator's grant is the
  one key that opens it. Who may change or delete a record by role does not move: an owner who
  renames or removes a member's record is answered exactly as before. And a record naming no
  creator, or a type declaring no member privacy, or an instance whose fence is not armed, all keep
  the read they have today.

  Notifications are not re-specified here. They are already stricter than this rule, and
  notification_inbox.feature pins an admin being refused both the read and the mark-as-read.

  The type is "diary" throughout: a type a service declares member-private, which core's own fence
  tests already name, so no scenario below has to decide that some shipped type ought to be private.

  Scenario Outline: An account owner asking for a member's member-private record by id is told it is not found
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance keeps every record inside an account, so the account fence is armed
    And the instance declares the type "diary" member-private
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" also belongs to "Harbor Legal"
    And "counsel@harborlegal.example" has a "diary" named "Clinic notes" in "Harbor Legal"
    When "ops@harborlegal.example" asks for that diary by its id <through>
    Then the request is refused as not found
    And the answer carries none of the diary's contents

    Examples:
      | through                  |
      | over MCP                 |
      | through the resource API |

  Scenario: An account admin is told the same as the owner
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance keeps every record inside an account, so the account fence is armed
    And the instance declares the type "diary" member-private
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "clerk@harborlegal.example" also belongs to "Harbor Legal" with the role "admin"
    And "counsel@harborlegal.example" has a "diary" named "Clinic notes" in "Harbor Legal"
    When "clerk@harborlegal.example" asks for that diary by its id over MCP
    Then the request is refused as not found
    And the answer carries none of the diary's contents

  Scenario: The member whose record it is still reads it
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance keeps every record inside an account, so the account fence is armed
    And the instance declares the type "diary" member-private
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" also belongs to "Harbor Legal"
    And "counsel@harborlegal.example" has a "diary" named "Clinic notes" in "Harbor Legal"
    When "counsel@harborlegal.example" asks for that diary by its id over MCP
    Then the diary they are given is named "Clinic notes"

  Scenario: A read the creator granted still opens the record to the account's owner
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance keeps every record inside an account, so the account fence is armed
    And the instance declares the type "diary" member-private
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" has a "diary" named "Clinic notes" in "Harbor Legal"
    And "counsel@harborlegal.example" has granted "ops@harborlegal.example" read on that diary
    When "ops@harborlegal.example" asks for that diary by its id over MCP
    Then the diary they are given is named "Clinic notes"

  Scenario Outline: An account owner may not manage the permissions on a member's member-private record
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance keeps every record inside an account, so the account fence is armed
    And the instance declares the type "diary" member-private
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" has a "diary" named "Clinic notes" in "Harbor Legal"
    When "ops@harborlegal.example" <attempts> through the resource API
    Then the attempt is refused
    And "ops@harborlegal.example" is still told that diary is not found

    Examples:
      | attempts                                              |
      | lists the permissions on that diary                   |
      | grants themselves read on that diary                  |
      | grants "clerk@harborlegal.example" read on that diary |

  Scenario: An account owner may still rename a member's member-private record
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance keeps every record inside an account, so the account fence is armed
    And the instance declares the type "diary" member-private
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" also belongs to "Harbor Legal"
    And "counsel@harborlegal.example" has a "diary" named "Clinic notes" in "Harbor Legal"
    When "ops@harborlegal.example" renames that diary to "Ward rounds" through the resource API
    Then the rename succeeds
    And "counsel@harborlegal.example" sees that diary named "Ward rounds" in their own listing

  Scenario: An account owner may still delete a member's member-private record
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance keeps every record inside an account, so the account fence is armed
    And the instance declares the type "diary" member-private
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" also belongs to "Harbor Legal"
    And "counsel@harborlegal.example" has a "diary" named "Clinic notes" in "Harbor Legal"
    When "ops@harborlegal.example" deletes that diary through the resource API
    Then the deletion succeeds
    And "counsel@harborlegal.example" no longer sees "Clinic notes" in their own listing

  Scenario: A member-private record that names no creator stays the account owner's to read
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance keeps every record inside an account, so the account fence is armed
    And the instance declares the type "diary" member-private
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "Harbor Legal" holds a "diary" named "Ward rounds" that names no creator
    When "ops@harborlegal.example" asks for that diary by its id over MCP
    Then the diary they are given is named "Ward rounds"

  Scenario: A type the service did not declare member-private is still open to the account's owner
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance keeps every record inside an account, so the account fence is armed
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" also belongs to "Harbor Legal"
    And "counsel@harborlegal.example" has a "project" named "Q3 Roadmap" in "Harbor Legal"
    When "ops@harborlegal.example" asks for that project by its id over MCP
    Then the project they are given is named "Q3 Roadmap"

  Scenario: An instance whose account fence is not armed keeps the read it has today
    Given a WeOS instance where password sign-in is enabled and requests are authenticated by their session
    And the instance stores records with no account, so the account fence is not armed
    And the instance declares the type "diary" member-private
    And the account "Harbor Legal", whose owner "ops@harborlegal.example" signs in with password "correct-horse-battery-staple"
    And "counsel@harborlegal.example" also belongs to "Harbor Legal"
    And "counsel@harborlegal.example" has a "diary" named "Clinic notes" in "Harbor Legal"
    When "ops@harborlegal.example" asks for that diary by its id over MCP
    Then the diary they are given is named "Clinic notes"
