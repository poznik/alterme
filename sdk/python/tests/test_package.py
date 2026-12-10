import alterme


def test_version_is_set():
    assert alterme.__version__.count(".") == 2
