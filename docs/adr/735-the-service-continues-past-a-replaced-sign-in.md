# 735: an operator may have the service continue past a replaced sign-in

## Context

A resumed conversation stops on a dialog when the signed-in account is no longer the one that
started it (#629). Every such session waits for a person or a client. The machine's owner asked for
the service to accept it. Continuing shares the conversation, including files the agent read, with
the new account.

## Decision

A machine setting, `accountChanged: "ask" | "continue"`, default `ask`. With `continue` the service
answers the one "Continue, and don't ask again" option. The rules are in
[spec/session-abstraction.md](../spec/session-abstraction.md) §2.7.

- **Only a replaced sign-in.** A session keeps its account (ADR 795). The service answers when the
  session's account is signed in under the dialog's new address and no other held account has the
  old one, so no conversation is carried between two accounts the machine holds.
- **The addresses on the screen are the evidence.** The stored history is overwritten by whichever
  session shows a conversation last, and an account's id is its folder's name, which does not change
  when the sign-in inside it does.
- **What cannot be read refuses.** One unreadable sign-in might hold either address.
- **A loop of its own.** A dialog can appear on a session nobody is reading, long after it was
  created. The other loops stop when no client, label or setting of theirs asks for them.
- **The ordinary answer path.** The same composer lock, fresh capture and nonce check as `respond`,
  with the account rule asked again on the capture the key is sent on.
- **The mark is saved before the key**, keyed on pane, start time and nonce: the nonce is a hash of
  the words, which two sessions share.

## Alternatives rejected

- **A create-time consent.** It reaches sessions being created, not the ones already waiting.
- **Answering whatever the option says.** A held second account would then receive a conversation
  nobody moved on purpose.
- **Storing the accounts' identifiers from the conversation record.** More reading of a file whose
  format is the runtime's own, for a dialog that already names both.

## Limits

- The dialog has not been captured live. Its wording is taken from the runtime's own strings and the
  description on #629; whether a second screen follows the option is not measured.
- A dialog whose option does not offer "don't ask again" (seen on #719) stays a person's.
- Two accounts with the same address cannot be told apart, so the dialog is left.
