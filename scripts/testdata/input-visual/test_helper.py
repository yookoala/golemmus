#!/usr/bin/env python3
"""Focused tests for exact pixel contracts used by the input capture helper."""

import importlib.util
import pathlib
import unittest

from PIL import Image, ImageDraw


HELPER_PATH = pathlib.Path(__file__).resolve().parents[2] / "test-sidebar-visual.py"
SPEC = importlib.util.spec_from_file_location("sidebar_visual", HELPER_PATH)
HELPER = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(HELPER)


class InputPixelContractTests(unittest.TestCase):
    def setUp(self):
        # 12x24 cells, 20x8 PTY; input occupies the final three rows.
        self.columns, self.rows = 20, 8
        self.main_width, self.input_height = 15, 3
        self.parent = (18, 52, 86)
        self.image = Image.new("RGB", (self.columns * 12, self.rows * 24), self.parent)
        draw = ImageDraw.Draw(self.image)
        input_top = (self.rows - self.input_height) * 24
        input_bg, accent = (38, 38, 38), (94, 234, 211)
        # Top and separator are rows 0 and 1; bottom is half input/half parent.
        for row in (0, 1):
            y0 = input_top + row * 24
            draw.rectangle((0, y0, self.main_width * 12 - 1, y0 + 23), fill=input_bg)
            draw.rectangle((0, y0, 11, y0 + 23), fill=accent)
        bottom = input_top + 2 * 24
        draw.rectangle((0, bottom, self.main_width * 12 - 1, bottom + 11), fill=input_bg)
        draw.rectangle((0, bottom, 11, bottom + 11), fill=accent)
        sidebar_left = (self.main_width + 1) * 12
        draw.rectangle((sidebar_left, (self.rows - 1) * 24,
                        sidebar_left + 11, self.rows * 24 - 1), fill=(28, 30, 36))

    def assert_contract_passes(self):
        HELPER.assert_input_pixels(
            self.image, self.columns, self.rows, self.main_width,
            self.input_height, self.parent, focused=True,
        )

    def test_exact_input_surface_and_gutter_pass(self):
        self.assert_contract_passes()

    def test_wrong_half_row_pixel_is_rejected(self):
        self.image.putpixel((17, (self.rows - 1) * 24), (39, 38, 38))
        with self.assertRaises(HELPER.ImageMismatch):
            self.assert_contract_passes()

    def test_gutter_pixel_is_rejected(self):
        self.image.putpixel((self.main_width * 12, 20), (0, 0, 0))
        with self.assertRaises(HELPER.ImageMismatch):
            self.assert_contract_passes()

    def test_extra_parent_column_after_gutter_is_rejected(self):
        sidebar_x = (self.main_width + 1) * 12
        self.image.putpixel((sidebar_x, (self.rows - 1) * 24), self.parent)
        with self.assertRaises(HELPER.ImageMismatch):
            self.assert_contract_passes()

    def test_no_color_detector_rejects_basic_and_extended_color_sgr(self):
        for sample in ("\x1b[31mred\x1b[0m", "\x1b[48;5;4mblue background\x1b[0m",
                       "\x1b[38;2;1;2;3mtruecolor\x1b[0m"):
            with self.subTest(sample=sample):
                self.assertTrue(HELPER.has_color_sgr(sample))

    def test_no_color_detector_allows_noncolor_sgr(self):
        self.assertFalse(HELPER.has_color_sgr("\x1b[1m bold \x1b[4m underline \x1b[0m"))


if __name__ == "__main__":
    unittest.main()
