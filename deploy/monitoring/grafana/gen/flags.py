"""The flag chips and the register bits behind them, shared by the Port Status
card and Telemetry. Link Finder's come from prometheus/rules.yml
(credo-linkfinder), on the same bits."""

# The Flags chips of the Port Status card, in order; the optical ones only on
# the media side.
# Rating categories light while the category is holding the rating down: yellow,
# Link Dwn Ctr red. (category, chip, optical)
RATING_CHIPS = [
    ("EYE_HEIGHT", "Eye Ht", False), ("SNR", "SNR", False), ("MPI", "MPI", True),
    ("PRE_FEC_BER", "Pre-FEC BER", False), ("FEC_BIN_COUNTER", "FEC Bin Ctr", False), ("LINK_DOWN_COUNTER", "Link Dwn Ctr", False),
]
# Register conditions, high and low: red on the alarm bit, yellow on the
# warning bit, relabelled "Temp High" / "Temp Low" while one is on. Bits are
# numbered from the least significant. (chip, register, (high alarm, high warning),
# (low alarm, low warning), optical)
FLAG_CHIPS = [
    ("Temp", "module_flag", (0, 2), (1, 3), False),
    ("VCC", "module_flag", (4, 6), (5, 7), False),
    ("Opt Tx", "optical_power_flag", (0, 2), (1, 3), True),
    ("Opt Rx", "optical_power_flag", (4, 6), (5, 7), True),
    ("Laser Bias", "optical_laser_bias_flag", (0, 2), (1, 3), True),
]


def any_bit(byte, bits):
    return "(" + " + ".join(f"(floor({byte} / {2 ** b}) % 2)" for b in bits) + ")"
