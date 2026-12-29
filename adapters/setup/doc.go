// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package setup is the setup file and the direct move of the setup file's format, byte for byte as the
// phone's OutwrightSetup has them: the passphrase-encrypted OpenPGP message and its bundle, the
// pairing code, the Noise_NNpsk0 handshake and the records of a move. Everything it reads is
// hostile; every failure is one of its Error values and carries no secret.
package setup
