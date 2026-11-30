import SwiftUI
import ChessTutor

struct PieceGlyph: View {
    let piece: Piece
    var body: some View {
        Text(glyph)
            .font(.system(size: 34))
            .shadow(color: .black.opacity(0.35), radius: 1, y: 1)
    }
    private var glyph: String {
        let table = [
            "wp": "♙", "wn": "♘", "wb": "♗", "wr": "♖", "wq": "♕", "wk": "♔",
            "bp": "♟", "bn": "♞", "bb": "♝", "br": "♜", "bq": "♛", "bk": "♚",
        ]
        return table["\(piece.color.rawValue.prefix(1))\(piece.type.letter)"] ?? "?"
    }
}

struct SquareView: View {
    let square: Square
    let piece: Piece?
    let isLight: Bool
    let isSelected: Bool
    let isLegalTarget: Bool
    let isHintSource: Bool
    let isHintTarget: Bool
    let isCheckSquare: Bool
    let onTap: () -> Void

    var body: some View {
        ZStack {
            Rectangle()
                .fill(isLight ? Color(red: 0.94, green: 0.90, blue: 0.80)
                               : Color(red: 0.55, green: 0.70, blue: 0.60))
            if isSelected {
                Rectangle().fill(Color.blue.opacity(0.35))
            }
            if isHintSource || isHintTarget {
                Rectangle().stroke(Color.orange, lineWidth: 3)
            }
            if isLegalTarget {
                Circle()
                    .fill(piece == nil ? Color.green.opacity(0.35) : Color.red.opacity(0.45))
                    .frame(width: piece == nil ? 16 : 58,
                           height: piece == nil ? 16 : 58)
            }
            if isCheckSquare {
                Circle().fill(Color.red.opacity(0.5)).frame(width: 58, height: 58)
            }
            if let p = piece { PieceGlyph(piece: p) }
        }
        .contentShape(Rectangle())
        .onTapGesture(perform: onTap)
        .overlay(alignment: .bottomTrailing) {
            if square.file == 0 {
                Text("\(square.rank + 1)").font(.caption2).padding(2).foregroundStyle(.secondary)
            }
        }
        .accessibilityLabel("\(piece.map { "\($0.color.rawValue) \($0.type.rawValue)" } ?? "empty") on \(square.description)")
    }
}

struct ContentView: View {
    @State private var game = Game()
    @State private var selected: Square? = nil
    @State private var showHints = true
    @State private var hint: TutorHint? = nil
    @State private var status = "White to move — click a piece to see its legal moves."

    private var moves: [Move] { game.legalMoves() }

    var body: some View {
        HStack(spacing: 20) {
            VStack(spacing: 0) {
                ForEach((0..<8).reversed(), id: \.self) { rank in
                    HStack(spacing: 0) {
                        ForEach(0..<8, id: \.self) { file in
                            let sq = Square(file: file, rank: rank)
                            SquareView(
                                square: sq,
                                piece: game.position[sq],
                                isLight: (file + rank) % 2 == 0,
                                isSelected: selected == sq,
                                isLegalTarget: selected.map { sel in
                                    moves.contains { $0.from == sel && $0.to == sq }
                                } ?? false,
                                isHintSource: showHints && hint?.hintMove?.from == sq,
                                isHintTarget: showHints && hint?.hintMove?.to == sq,
                                isCheckSquare: showHints && hint?.inCheck == true && game.position[sq]?.type == .king && game.position[sq]?.color == game.turn,
                                onTap: { tap(sq) }
                            )
                            .frame(width: 64, height: 64)
                        }
                    }
                }
            }
            .border(Color.black, width: 2)

            VStack(alignment: .leading, spacing: 16) {
                Text("Chess Tutor").font(.title.bold())
                Text(status)
                    .frame(minHeight: 40)
                    .foregroundStyle(game.result.isCheckmate() ? Color.orange : .primary)

                Toggle("Show tutor hints", isOn: $showHints)
                if showHints, let h = hint {
                    if h.inCheck { Text("⚠️ You are in check.").foregroundStyle(.red) }
                    if h.capturesAvailable.isEmpty == false {
                        Text("Captures available: \(h.capturesAvailable.map { $0.from.description + "→" + $0.to.description }.joined(separator: ", "))")
                    }
                    if let hm = h.hintMove {
                        Text("Suggestion: \(hm.from) → \(hm.to) — \(h.hintReason).")
                    }
                }

                HStack {
                    Button("Hint") { hint = Tutor.hint(for: game) }
                    Button("Undo") { game.undo(); afterChange() }
                        .disabled(game.moveLog.isEmpty)
                    Button("New Game") { game = Game(); afterChange() }
                }

                Text("Moves: \(game.sanLog.joined(separator: "  "))")
                    .font(.footnote.monospaced())
                    .frame(maxWidth: 220, alignment: .leading)
            }
            .padding()
        }
        .padding(24)
        .onAppear { refresh() }
    }

    private func tap(_ sq: Square) {
        if let sel = selected {
            let candidates = moves.filter { $0.from == sel && $0.to == sq }
            if let move = candidates.first(where: { $0.promotion == nil }) ?? candidates.first {
                let mover = game.position[sel]!.color
                if game.make(move) {
                    selected = nil
                    refresh()
                    if case .checkmate(let w) = game.result {
                        status = "Checkmate — \(w == .white ? "White" : "Black") wins! Press New Game to play again."
                    } else if case .stalemate = game.result {
                        status = "Stalemate — draw."
                    } else {
                        status = "\(mover == .white ? "White" : "Black") played \(game.sanLog.last ?? ""). \(game.turn == .white ? "White" : "Black") to move."
                    }
                    return
                }
            }
            selected = nil
        }
        if let piece = game.position[sq], piece.color == game.turn {
            selected = sq
            status = "\(piece.color.rawValue.capitalized) \(piece.type.rawValue) selected — \(game.legalMoves(from: sq).count) legal move(s) highlighted."
        } else {
            status = "It's \(game.turn == .white ? "White" : "Black")'s turn."
        }
        refresh()
    }

    private func afterChange() {
        selected = nil
        refresh()
        status = "\(game.turn == .white ? "White" : "Black") to move."
    }

    private func refresh() { hint = showHints ? Tutor.hint(for: game) : nil }
}
