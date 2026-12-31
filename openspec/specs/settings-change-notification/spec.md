# settings-change-notification Specification

## Purpose

Lets the settings service notify watchers when settings change: a watch stream delivers the full current state on connect and an update on every change, self-healing across stream breaks so watchers converge on the latest settings without a separate reconciliation mechanism.

## Requirements

### Requirement: Settings changes are streamed to watchers
The settings service SHALL expose a watch stream that delivers settings changes to connected watchers. When a watcher connects, the system SHALL first send the full current state of the settings the watcher watches; every subsequent change SHALL be delivered as an update carrying the changed settings.

#### Scenario: Watcher receives full state on connect
- **WHEN** a watcher opens a watch stream for a service's settings
- **THEN** the system SHALL send the full current state of those settings before delivering any changes

#### Scenario: Change is delivered to watchers
- **WHEN** the watched settings change
- **THEN** every connected watcher of those settings SHALL receive an update carrying the changed settings

#### Scenario: Changes outside the watch scope are not delivered
- **WHEN** settings of a service the watcher does not watch change
- **THEN** the watch stream SHALL NOT deliver updates for them

### Requirement: Watch streams self-heal by resending full state
A watch stream SHALL be self-healing: when the stream breaks and the watcher re-establishes it, the system SHALL resend the full current state so the watcher's view converges on the latest settings without a separate reconciliation mechanism.

#### Scenario: Reconnect after a stream break
- **WHEN** a watch stream breaks and the watcher re-establishes it
- **THEN** the system SHALL send the full current state of the watched settings on the new stream

#### Scenario: Changes during a break are not lost
- **WHEN** the watched settings changed one or more times while the stream was broken, and the watcher re-establishes
- **THEN** the full current state the system sends SHALL reflect every change that occurred during the break
