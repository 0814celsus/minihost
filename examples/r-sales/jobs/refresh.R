# Simulates pulling fresh data from a source system.
out <- Sys.getenv("SALES_FILE", "/data/sales.csv")
set.seed(as.integer(Sys.time()) %/% 3600)
days <- seq(Sys.Date() - 89, Sys.Date(), by = "day")
regions <- c("North", "South", "East", "West")
sales <- expand.grid(date = days, region = regions)
sales$revenue <- round(1000 + 300 * sin(as.numeric(sales$date) / 9) +
                         rnorm(nrow(sales), 0, 120) + 150 * as.integer(sales$region), 2)
write.csv(sales, out, row.names = FALSE)
cat(sprintf("wrote %d rows to %s\n", nrow(sales), out))
