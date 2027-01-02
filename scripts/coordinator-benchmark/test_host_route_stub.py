"""A stand-in host must refuse a file write that does not name its checkout."""
import unittest

from host_route_stub import host_route

PROJECT = "/v1/projects/p"


class HostRouteTests(unittest.TestCase):
    def test_file_writes_must_name_the_project_checkout(self):
        for method, route in (
            ("POST", "/editor-documents"), ("POST", "/source"), ("PUT", "/source"), ("DELETE", "/source"),
            ("POST", "/source/rename"), ("POST", "/source/copy"), ("POST", "/source/versions/v1/restore"),
        ):
            with self.subTest(method=method, route=route):
                path = PROJECT + route
                self.assertEqual(host_route(method, path + "?checkout_target=project"), path)
                for query in ("", "?checkout_target=", "?checkout_target=worker",
                              "?checkout_target=project&worktree_id=w1"):
                    with self.assertRaises(AssertionError):
                        host_route(method, path + query)

    def test_other_routes_and_parameters_reach_the_stand_in_unchanged(self):
        self.assertEqual(host_route("GET", PROJECT + "/source?path=a%2Fb"), PROJECT + "/source?path=a%2Fb")
        self.assertEqual(host_route("PUT", PROJECT + "/editor-documents/d1"), PROJECT + "/editor-documents/d1")
        self.assertEqual(host_route("DELETE", PROJECT + "/source?path=a+b&checkout_target=project"),
                         PROJECT + "/source?path=a+b")


if __name__ == "__main__":
    unittest.main()
