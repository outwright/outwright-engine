// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

// What search finds (#237): a message on its way in (the sync fetches its body ahead) is found once
// its body is here; one kept without its body on purpose is found by what is stored once it waits
// no more; Junk is never found.
