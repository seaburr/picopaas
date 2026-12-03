"""Custom domains behind Cloudflare's proxy: all_in_cloudflare() and the verify() Cloudflare path."""
import pytest

from app import config
from app import custom_domains as cd
from app.cloudflare_ips import all_in_cloudflare

HOST = "blog.example.com"
TARGET = config.CUSTOM_DOMAIN_CNAME_TARGET
LB = "203.0.113.10"
CF4 = "104.21.5.9"
CF4B = "172.67.1.2"
CF6 = "2606:4700:3030::6815:509"


class Lk:
    def __init__(self, txt=("tok",), host_a=(), lb=(LB,)):
        self._txt, self._host, self._lb = list(txt), set(host_a), set(lb)

    def txt(self, name):
        return list(self._txt)

    def a(self, name):
        return set(self._lb if name == TARGET else self._host)

    def aaaa(self, name):
        return {x for x in self.a(name) if ":" in x}


def test_cf_ipv4_only_passes():
    assert cd.verify(HOST, "tok", lookup=Lk(host_a={CF4, CF4B})) == "cloudflare"


def test_cf_ipv4_and_ipv6_passes():
    assert cd.verify(HOST, "tok", lookup=Lk(host_a={CF4, CF6})) == "cloudflare"


def test_cf_passes_even_if_our_lb_does_not_resolve():
    assert cd.verify(HOST, "tok", lookup=Lk(host_a={CF4}, lb=())) == "cloudflare"


def test_mixed_cf_and_other_fails():
    with pytest.raises(cd.CustomDomainError, match="Cloudflare"):
        cd.verify(HOST, "tok", lookup=Lk(host_a={CF4, "198.51.100.7"}))


def test_mixed_cf_and_non_cf_ipv6_fails():
    with pytest.raises(cd.CustomDomainError):
        cd.verify(HOST, "tok", lookup=Lk(host_a={CF4, "2001:db8::1"}))


def test_aaaa_outside_cloudflare_fails_even_if_a_is_cloudflare():
    class L(Lk):
        def aaaa(self, name):
            return {"2001:db8::1"}

    with pytest.raises(cd.CustomDomainError):
        cd.verify(HOST, "tok", lookup=L(host_a={CF4}))


@pytest.mark.parametrize("txt", [[], ["wrong"]])
def test_txt_checked_first_with_cf_addresses(txt):
    with pytest.raises(cd.CustomDomainError, match="ownership record|doesn't match"):
        cd.verify(HOST, "tok", lookup=Lk(txt=txt, host_a={CF4}))


def test_direct_path_unchanged():
    assert cd.verify(HOST, "tok", lookup=Lk(host_a={LB})) == "direct"


def test_non_cf_non_ours_still_fails_and_lb_missing_fails_closed():
    with pytest.raises(cd.CustomDomainError, match="not to the platform"):
        cd.verify(HOST, "tok", lookup=Lk(host_a={"198.51.100.7"}))
    with pytest.raises(cd.CustomDomainError, match="couldn't check"):
        cd.verify(HOST, "tok", lookup=Lk(host_a={"198.51.100.7"}, lb=()))


def test_nothing_resolving_still_fails():
    with pytest.raises(cd.CustomDomainError, match="doesn't resolve"):
        cd.verify(HOST, "tok", lookup=Lk(host_a=()))


@pytest.mark.parametrize("addrs,expected", [
    ([], False),
    (set(), False),
    (["not-an-ip"], False),
    ([CF4, "garbage"], False),
    ([""], False),
    (["173.245.48.0", "173.245.63.255"], True),      # first and last of 173.245.48.0/20
    (["173.245.47.255"], False),                      # just below
    (["173.245.64.0"], False),                        # just above
    (["104.16.0.0", "104.27.255.255"], True),         # 104.16.0.0/13 and 104.24.0.0/14
    (["104.28.0.0"], False),
    ([CF6], True),
    (["2606:4700::", "2606:4700:ffff:ffff:ffff:ffff:ffff:ffff"], True),
    (["2606:4701::"], False),
    (["2a06:98c0::1", "2a06:98c7:ffff::1"], True),    # /29
    (["2a06:98c8::1"], False),
    (["::ffff:104.16.0.1"], False),                   # mapped v4 isn't a pinned v6 range
    ([LB], False),
])
def test_all_in_cloudflare(addrs, expected):
    assert all_in_cloudflare(addrs) is expected
