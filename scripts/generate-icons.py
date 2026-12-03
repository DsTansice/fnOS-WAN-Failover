#!/usr/bin/env python3
"""Generate self-contained PNG app icons without third-party modules."""
import math
import os
import struct
import sys
import zlib


def chunk(kind, data):
    return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data) & 0xFFFFFFFF)


def new_image(size, color):
    return [[color for _ in range(size)] for _ in range(size)]


def rect(image, x0, y0, x1, y1, color, radius=0):
    n = len(image)
    for y in range(max(0, y0), min(n, y1)):
        for x in range(max(0, x0), min(n, x1)):
            if radius:
                cx = min(max(x, x0 + radius), x1 - radius - 1)
                cy = min(max(y, y0 + radius), y1 - radius - 1)
                if (x - cx) ** 2 + (y - cy) ** 2 > radius ** 2:
                    continue
            image[y][x] = color


def circle(image, cx, cy, radius, color):
    n = len(image)
    for y in range(max(0, cy - radius), min(n, cy + radius + 1)):
        for x in range(max(0, cx - radius), min(n, cx + radius + 1)):
            if (x - cx) ** 2 + (y - cy) ** 2 <= radius ** 2:
                image[y][x] = color


def line(image, x0, y0, x1, y1, color, width=1):
    dx, dy = abs(x1 - x0), -abs(y1 - y0)
    sx, sy = (1 if x0 < x1 else -1), (1 if y0 < y1 else -1)
    error = dx + dy
    while True:
        circle(image, x0, y0, width, color)
        if x0 == x1 and y0 == y1:
            break
        twice = 2 * error
        if twice >= dy:
            error += dy
            x0 += sx
        if twice <= dx:
            error += dx
            y0 += sy


def render(size):
    scale = size / 256
    px = lambda value: max(1, round(value * scale))
    bg = (12, 24, 42)
    image = new_image(size, bg)
    # Soft blue-green accent discs and two network endpoints.
    circle(image, px(128), px(128), px(103), (18, 43, 66))
    rect(image, px(35), px(78), px(111), px(175), (31, 83, 125), px(13))
    rect(image, px(145), px(78), px(221), px(175), (25, 117, 101), px(13))
    # Ethernet ports and link LEDs.
    for x in (52, 72, 92, 162, 182, 202):
        rect(image, px(x), px(99), px(x + 10), px(112), (175, 220, 247), px(2))
        rect(image, px(x), px(121), px(x + 10), px(134), (175, 220, 247), px(2))
    for x in (55, 67, 79, 91):
        circle(image, px(x), px(151), px(3), (83, 222, 164))
    for x in (165, 177, 189, 201):
        circle(image, px(x), px(151), px(3), (255, 195, 91))
    # Bidirectional failover arrows.
    line(image, px(83), px(202), px(173), px(202), (79, 190, 255), px(5))
    line(image, px(83), px(202), px(99), px(190), (79, 190, 255), px(5))
    line(image, px(83), px(202), px(99), px(214), (79, 190, 255), px(5))
    line(image, px(173), px(222), px(83), px(222), (64, 211, 157), px(5))
    line(image, px(173), px(222), px(157), px(210), (64, 211, 157), px(5))
    line(image, px(173), px(222), px(157), px(234), (64, 211, 157), px(5))
    return image


def write_png(path, image):
    size = len(image)
    raw = b"".join(b"\0" + bytes(channel for pixel in row for channel in pixel) for row in image)
    header = struct.pack(">IIBBBBB", size, size, 8, 2, 0, 0, 0)
    with open(path, "wb") as stream:
        stream.write(b"\x89PNG\r\n\x1a\n")
        stream.write(chunk(b"IHDR", header))
        stream.write(chunk(b"IDAT", zlib.compress(raw, 9)))
        stream.write(chunk(b"IEND", b""))


def resize(image, size):
    src = len(image)
    return [[image[min(src - 1, int(y * src / size))][min(src - 1, int(x * src / size))] for x in range(size)] for y in range(size)]


def main():
    out = sys.argv[1] if len(sys.argv) > 1 else "deploy/fnos"
    os.makedirs(out, exist_ok=True)
    large = render(256)
    write_png(os.path.join(out, "ICON_256.PNG"), large)
    write_png(os.path.join(out, "ICON.PNG"), resize(large, 64))
    ui_images = os.path.join(out, "app", "ui", "images")
    os.makedirs(ui_images, exist_ok=True)
    write_png(os.path.join(ui_images, "icon_256.png"), large)
    write_png(os.path.join(ui_images, "icon_64.png"), resize(large, 64))


if __name__ == "__main__":
    main()
