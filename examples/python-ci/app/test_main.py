import unittest

from main import VERSION, greeting


class TestGreeting(unittest.TestCase):
    def test_greeting(self):
        g = greeting()
        self.assertTrue(g.startswith("hello from basalt CI"))
        self.assertIn(VERSION, g)


if __name__ == "__main__":
    unittest.main()
