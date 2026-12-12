import imaplib
import ssl
from email.message import EmailMessage
from unittest.mock import Mock, call, patch

import pytest

from mailbox_client import Mailbox, TooLarge


@pytest.fixture
def client():
    return Mock(spec=imaplib.IMAP4)


def test_tls(client):
    with patch("imaplib.IMAP4_SSL", return_value=client) as connect:
        box = Mailbox.connect("mail.example.com", 993, "alice", "test", max_bytes=1024)
        options = connect.call_args.kwargs
        assert options["ssl_context"].verify_mode == ssl.CERT_REQUIRED
        assert options["ssl_context"].check_hostname
        assert options["timeout"] > 0
        client.login.assert_called_once_with('"alice"', "test")
        box.close()
        client.logout.assert_called_once()


def test_list_and_examine(client):
    client.list.return_value = (
        "OK",
        [
            b'(\\NoSelect) "/" Parent',
            b"() NIL inbox",
            rb'() "/" "A &- \"B\"/&ZcWITA-"',
            (b'() "/" {5}', b"Draft"),
            b"",
        ],
    )
    client.select.return_value = "OK", [b"2"]
    client.response.side_effect = [("UIDVALIDITY", [b"20"]), ("EXPUNGE", [None])]
    client.uid.return_value = "OK", [b"815 12"]
    box = Mailbox(client, max_bytes=1024)
    names = box.folders()
    assert names == ["INBOX", 'A & "B"/旅行', "Draft"]
    assert box.select(names[1]) == (20, [12, 815])
    client.select.assert_called_once_with(r'"A &- \"B\"/&ZcWITA-"', readonly=True)
    client.uid.assert_called_once_with("SEARCH", None, "ALL")


def test_empty_folder(client):
    client.select.return_value = "OK", [b"0"]
    client.response.side_effect = [("UIDVALIDITY", [b"1"]), ("EXPUNGE", [None])]
    client.uid.return_value = "OK", [b""]
    assert Mailbox(client, max_bytes=1024).select("INBOX") == (1, [])


def test_non_ascii_name_is_not_inbox(client):
    client.list.return_value = "OK", [b"() NIL inbox", b"() NIL &ATE-nbox"]
    assert Mailbox(client, max_bytes=1024).folders() == ["INBOX", "\u0131nbox"]


def test_status(client):
    box = Mailbox(client, max_bytes=1024)
    client.status.return_value = "OK", [b'"A &- B" (messages 0 UIDNEXT 4 UIDVALIDITY 7)']
    assert box.status("A & B") == (7, 4, 0)
    client.status.assert_called_once_with('"A &- B"', "(UIDVALIDITY UIDNEXT MESSAGES)")
    client.status.return_value = "OK", [b"INBOX (UIDVALIDITY 7 MESSAGES 4)"]
    assert box.status("INBOX") is None
    client.status.side_effect = imaplib.IMAP4.error
    assert box.status("INBOX") is None
    client.status.side_effect = imaplib.IMAP4.abort
    with pytest.raises(imaplib.IMAP4.abort):
        box.status("INBOX")


def test_paged_search(client, monkeypatch):
    monkeypatch.setattr("mailbox_client._PAGE", 2)
    box = Mailbox(client, max_bytes=1024)
    client.select.return_value = "OK", [b"3"]
    client.response.side_effect = [("UIDVALIDITY", [b"8"]), ("EXPUNGE", [None])]
    client.uid.side_effect = [("OK", [b"9 2"]), ("OK", [b"4294967295"])]
    assert box.select("INBOX") == (8, [2, 9, 4294967295])
    assert client.uid.call_args_list == [
        call("SEARCH", None, "1:2"),
        call("SEARCH", None, "3:3"),
    ]


@pytest.mark.parametrize("last, expunge", [(b"9", None), (b"", None), (b"18", b"1")])
def test_reject_shifted_pages(client, monkeypatch, last, expunge):
    monkeypatch.setattr("mailbox_client._PAGE", 2)
    client.select.return_value = "OK", [b"3"]
    client.response.side_effect = [("UIDVALIDITY", [b"8"]), ("EXPUNGE", [expunge])]
    client.uid.side_effect = [("OK", [b"2 9"]), ("OK", [last])]
    with pytest.raises(imaplib.IMAP4.error):
        Mailbox(client, max_bytes=1024).select("INBOX")


@pytest.mark.parametrize(
    ("epoch", "reply"),
    [
        (None, ("OK", [b"1 2"])),
        (b"0", ("OK", [b"1 2"])),
        (b"1", ("NO", [b""])),
        (b"1", ("OK", [None])),
        (b"1", ("OK", [b"1"])),
        (b"1", ("OK", [b"1 1"])),
        (b"1", ("OK", [b"1 x"])),
    ],
)
def test_invalid_snapshot(client, epoch, reply):
    client.select.return_value = "OK", [b"2"]
    client.response.return_value = "UIDVALIDITY", [epoch]
    client.uid.return_value = reply
    with pytest.raises(imaplib.IMAP4.error):
        Mailbox(client, max_bytes=1024).select("INBOX")


def metadata(size, uid=9):
    line = f'1 (UID {uid} RFC822.SIZE {size} INTERNALDATE " 1-Jan-2024 01:10:11 +0200")'
    return "OK", [line.encode()]


def literal(data, uid=9):
    return "OK", [(b"1 (BODY[]<0> {%d}" % len(data), data), f" UID {uid})".encode()]


def test_fetch_message(client):
    msg = EmailMessage()
    msg["From"] = "Alice <alice@example.com>"
    msg["Subject"] = "Résumé"
    msg["Date"] = "Mon, 1 Jan 2024 16:00:00 -0300"
    msg["References"] = "<root@example.com> <other@example.com>"
    msg["In-Reply-To"] = "<parent@example.com>"
    msg.set_content("Plain")
    msg.add_alternative("<p>Fallback</p>", subtype="html")
    msg.add_attachment(b"\x00\xff", maintype="image", subtype="png", filename="sample.png")
    msg.add_attachment("Notes", filename="sample.txt")
    data = msg.as_bytes()
    client.uid.side_effect = [metadata(len(data)), literal(data)]
    mail = Mailbox(client, max_bytes=len(data)).fetch(9)
    assert client.uid.call_args_list == [
        call("FETCH", "9", "(UID RFC822.SIZE INTERNALDATE)"),
        call("FETCH", "9", f"(UID BODY.PEEK[]<0.{len(data) + 1}>)"),
    ]
    assert mail.at == "2024-01-01T19:00:00Z"
    assert mail.body == {
        "text": "Plain\n",
        "subject": "Résumé",
        "author": {
            "address": "alice@example.com",
            "ref": "mailto:alice@example.com",
            "name": "Alice",
        },
        "thread": "<root@example.com>",
        "reply_to": "<parent@example.com>",
    }
    assert mail.attachments == (("image/png", b"\x00\xff"), ("text/plain", b"Notes\n"))


def test_expired_permission_stops_before_body(client):
    client.uid.return_value = metadata(1)
    check = Mock(side_effect=PermissionError)
    with pytest.raises(PermissionError):
        Mailbox(client, max_bytes=1024).fetch(9, before_body=check)
    client.uid.assert_called_once_with("FETCH", "9", "(UID RFC822.SIZE INTERNALDATE)")


def test_forwarded_message(client):
    original = EmailMessage()
    original.set_content("Original")
    msg = EmailMessage()
    msg.set_content("Forwarded")
    msg.add_attachment(original)
    data = msg.as_bytes()
    client.uid.side_effect = [metadata(len(data)), literal(data)]
    mail = Mailbox(client, max_bytes=1024).fetch(9)
    assert mail.body["text"] == "Forwarded\n"
    assert mail.attachments[0][0] == "message/rfc822"
    assert b"Original" in mail.attachments[0][1]


def test_mixed_text_parts_are_preserved(client):
    msg = EmailMessage()
    msg.set_content("First")
    msg.make_mixed()
    extra = EmailMessage()
    extra.set_content("Second")
    msg.attach(extra)
    data = msg.as_bytes()
    client.uid.side_effect = [metadata(len(data)), literal(data)]
    mail = Mailbox(client, max_bytes=len(data)).fetch(9)
    assert mail.body["text"] == "First\n"
    assert mail.attachments == (("text/plain", b"Second\n"),)


def test_html_and_internal_date(client):
    data = (
        b"Date: invalid\r\nContent-Type: text/html; charset=unknown-test\r\n"
        b"References: <first@example.com> <last@example.com>\r\n\r\n"
        b"<style>style</style><p>A &amp; B<br>C</p><script>hidden</script>"
    )
    client.uid.side_effect = [metadata(len(data)), literal(data)]
    mail = Mailbox(client, max_bytes=1024).fetch(9)
    assert mail.at == "2023-12-31T23:10:11Z"
    assert mail.body == {
        "text": "A & B\nC",
        "thread": "<first@example.com>",
        "reply_to": "<last@example.com>",
    }


@pytest.mark.parametrize(
    ("replies", "error"),
    [
        ([metadata(2)], TooLarge),
        ([metadata(1), literal(b"xx")], TooLarge),
        ([metadata(1), literal(b"")], imaplib.IMAP4.error),
        ([metadata(1, uid=7)], imaplib.IMAP4.error),
        ([metadata(1), literal(b"x", uid=7)], imaplib.IMAP4.error),
        ([("OK", [None])], FileNotFoundError),
        ([metadata(1), ("OK", [None])], FileNotFoundError),
        ([("NO", [None])], imaplib.IMAP4.error),
    ],
)
def test_failed_fetch(client, replies, error):
    client.uid.side_effect = replies
    with pytest.raises(error):
        Mailbox(client, max_bytes=1).fetch(9)
    assert client.uid.call_count == len(replies)
