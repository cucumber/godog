Feature: items
  Items can be created and read back

  Scenario: Create an item and read it back
    Given an item service client
    When I create an item named "apple"
    Then the item can be read back with name "apple"
