# Why each golden reads as it does

One line per golden: file, SHA-256, reason. A changed golden needs its new hash and a
new reason, or `TestGoldenReasons` fails. Each of these was first recorded equal, byte
for byte, to its `opencode-1x` golden: both lines read the same through the service.

echo_once.json abc5b0234128f0bef6ad79bd19c707c0527a757a28f97c9c96765fa813361455 first recording: one user entry and one assistant entry; each delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
echo_none.json db7d687253f9001a35c57c6aaf3ca3f5a05dc41c58e964e40e04cdbe0e45494a muster #811: the record mirrors the engine, which never wrote the sent message, so there is no user entry
echo_late.json 65db9f1b1f204be043d5c835841e415510cbfdeda19ab3127050d2374e6fe534 muster #811: the record mirrors the engine, which wrote the sent message after its answer; each delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
echo_twice.json abc5b0234128f0bef6ad79bd19c707c0527a757a28f97c9c96765fa813361455 first recording: the engine listed one message id twice and the record holds it once (#800); each delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
send_idle.json abc5b0234128f0bef6ad79bd19c707c0527a757a28f97c9c96765fa813361455 first recording: a send to an idle session; each delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
second_send.json 911ac8f1571d4fdde3b4a76ff8b41ac21078826fce75ee079a13ce0e99ae3ba1 first recording: two exchanges in order; each delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
send_after_error.json 9861088895b7d7ea63af9e4956e8fd22d08317b9063222e9aa29a5ac8122826d first recording: the message that ended in an error is left out; each delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
tool_call.json 057f1d481d7c6aacc1593c2c0d45927d4db0f299e5ce69983b50c6a2c263b544 first recording: the call and its result are one completed entry; each delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
question_respond.json 14963804ede5d8c5be569858025923872c001102c3a274883d82150c5daca5b7 muster #812: the question is answered through `respond`, so the turn goes on and its assistant entry and turn are there; the delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
permission_respond.json fd450427d556c97d44ec83f98248a4fea1a7e5a3e19e00c9fc670cf3ec05caf7 first recording: the exchange after the ask was answered; each delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
interrupt.json 3de83259905b293649c7908eb5d8431e723433d18f584d20a69004fcef7f8028 first recording: the cut message is left out and the next exchange follows; each delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
close.json abc5b0234128f0bef6ad79bd19c707c0527a757a28f97c9c96765fa813361455 first recording: the last reading before the session was closed; each delivered user entry names its sender, here `unknown` because the caller has no configured kind (#738)
