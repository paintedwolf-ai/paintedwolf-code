walk <- function(rows, limit = 3, keep = function(x) x > 1, ...) {
  a <- 0; b <- 1
  for (row in rows) {
    if (row$x == a && row$y != b &&
        (a < limit || b > 4)) {
      while (a < 10 && b > 0) { a <- a + 2; b <- b - 1 }
    } else if (is.null(row$y)) { next } else { break }
  }
  kept <- Filter(keep, sapply(rows, function(r) { r[["x"]] * 2 }))
  label <- if (a > 3) "many" else paste0("few ", b)
  repeat { b <- b + 1; if (b > 3) break }
  out <- tryCatch({ stop("no") }, error = function(e) { conditionMessage(e) }, finally = { a <- 0 })
  names <- c(a = 1, `b c` = 2); grid <- matrix(1:4, nrow = 2)[1, , drop = FALSE]
  y <- kept |> sort(decreasing = TRUE) |> (\(x) x^2)()
  z <- names %in% 1:3 & !is.na(names)
  switch(label, many = 1, few = , other = { 2 }, stop("none"))
}
f <- y ~ x + log(z); walk(list(list(x = 1, y = 2L)), limit = 4) -> res
