// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

/// @title MockPriceFeed: a Chainlink AggregatorV3-style ETH/USD feed for the local chain.
/// @notice A fixed answer with 8 decimals. Rounds are hourly buckets derived from
///         block.timestamp: round r covers [r * 3600, (r + 1) * 3600) and was "updated" at
///         r * 3600, so latestRoundData() is never older than an hour (serverd's default max
///         age is 4500 s) and getRoundData(r) returns exactly what latestRoundData() returned
///         while r was current, which is what serverd's quote validation compares.
///         Test money only: the price never moves.
contract MockPriceFeed {
    uint256 public constant ROUND_SECONDS = 3600;
    int256 public immutable answer;

    error RoundNotAvailable(uint80 roundId);

    constructor(int256 answer_) {
        require(answer_ > 0, "answer must be positive");
        answer = answer_;
    }

    function decimals() external pure returns (uint8) {
        return 8;
    }

    function description() external pure returns (string memory) {
        return "ETH / USD (lunar local mock)";
    }

    function version() external pure returns (uint256) {
        return 4;
    }

    function latestRoundData()
        external
        view
        returns (uint80 roundId, int256 roundAnswer, uint256 startedAt, uint256 updatedAt, uint80 answeredInRound)
    {
        return _round(uint80(block.timestamp / ROUND_SECONDS));
    }

    function getRoundData(uint80 roundId)
        external
        view
        returns (uint80, int256, uint256, uint256, uint80)
    {
        if (roundId == 0 || roundId > block.timestamp / ROUND_SECONDS) revert RoundNotAvailable(roundId);
        return _round(roundId);
    }

    function _round(uint80 roundId) private view returns (uint80, int256, uint256, uint256, uint80) {
        uint256 at = uint256(roundId) * ROUND_SECONDS;
        return (roundId, answer, at, at, roundId);
    }
}
