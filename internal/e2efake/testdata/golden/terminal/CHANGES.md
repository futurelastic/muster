# Why each golden reads as it does

One line per golden: file, SHA-256, reason. A changed golden needs its new hash and a
new reason, or `TestGoldenReasons` fails.

echo_once.json abc5b0234128f0bef6ad79bd19c707c0527a757a28f97c9c96765fa813361455 muster #738: the user entry names its sender; the test token has no kind, so it reads unknown with the machine the call entered at
echo_none.json db7d687253f9001a35c57c6aaf3ca3f5a05dc41c58e964e40e04cdbe0e45494a muster #811: the record mirrors the engine, which never wrote the sent message, so there is no user entry
echo_late.json d0f9ef6a92a7f220da68813afa60caaf6f9a7c8e57cb784a51ffe43b339cd039 muster #811: the record mirrors the engine, which wrote the sent message after its answer; muster #738: the user entry reads unknown with no machine, because the line was written after the send had finished, so no send is tied to it
echo_twice.json 8858e883ffcaaf4a98fffdf502e17c8a7b3e3be85c2f9476e295de242b889d14 muster #851: one uuid is one message, so the repeated row reads once; the send's proof still sees two lines, so the entry reads unknown with no machine
send_idle.json abc5b0234128f0bef6ad79bd19c707c0527a757a28f97c9c96765fa813361455 muster #738: the user entry names its sender; the test token has no kind, so it reads unknown with the machine the call entered at
second_send.json 911ac8f1571d4fdde3b4a76ff8b41ac21078826fce75ee079a13ce0e99ae3ba1 muster #738: both user entries name their sender; the test token has no kind, so they read unknown with the machine the call entered at
send_after_error.json 101d26a95ba90da5e50d6e1c1a38d261d9569ecb352ffc9d071cceebe14934b4 muster #738: both user entries name their sender; the test token has no kind, so they read unknown with the machine the call entered at
tool_call.json 057f1d481d7c6aacc1593c2c0d45927d4db0f299e5ce69983b50c6a2c263b544 muster #738: the user entry names its sender; the test token has no kind, so it reads unknown with the machine the call entered at
question_respond.json 17b272bfac33c2b7572494013f8c08b9a32732f4666655a0d45e2953f22fb721 muster #738: the user entry names its sender; the test token has no kind, so it reads unknown with the machine the call entered at
permission_respond.json fd450427d556c97d44ec83f98248a4fea1a7e5a3e19e00c9fc670cf3ec05caf7 muster #738: the user entry names its sender; the test token has no kind, so it reads unknown with the machine the call entered at
interrupt.json 3de83259905b293649c7908eb5d8431e723433d18f584d20a69004fcef7f8028 muster #738: both user entries name their sender; the test token has no kind, so they read unknown with the machine the call entered at
close.json abc5b0234128f0bef6ad79bd19c707c0527a757a28f97c9c96765fa813361455 muster #738: the user entry names its sender; the test token has no kind, so it reads unknown with the machine the call entered at
