// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;
import {Ownable} from "./Ownable.sol";
interface IStore { function total() external view returns (uint256); }
library Kept { function twice(uint256 a) internal pure returns (uint256) { return a * 2; } }
abstract contract Store is Ownable, IStore {
    using Kept for uint256;
    enum Kind { One, Two } struct Point { uint256 x; uint256 y; }
    mapping(address => mapping(uint256 => Point)) private rows; uint256 public immutable limit;
    event Kept2(address indexed who, uint256 n); error TooMany(uint256 n);
    modifier small(uint256 n) { if (n > limit) revert TooMany(n); _; }
    constructor(uint256 limit_) Ownable(msg.sender) { limit = limit_; }
    receive() external payable { }
    function walk(Point[] calldata points, uint256 n) external payable small(n) returns (uint256 a, bool ok) {
        uint256 b = 1; a = 0;
        for (uint256 i = 0; i < points.length; i++) {
            if (points[i].x == a && points[i].y != b
                && (a < n || b > 4)) {
                while (a < 10 && b > 0) { a += b.twice(); b--; }
            } else if (b == 3) { continue; } else { break; }
        }
        (bool sent, ) = msg.sender.call{value: 1 ether}(""); require(sent, "no");
        try IStore(address(this)).total() returns (uint256 t) { a = t; } catch Error(string memory) { a = 1; } catch { a = 2; }
        unchecked { a = a > 3 ? a ** 2 : ~a; } assembly { let p := mload(0x40) if gt(p, 1) { mstore(p, a) } }
        emit Kept2(msg.sender, a); return (a, ok);
    }
}
