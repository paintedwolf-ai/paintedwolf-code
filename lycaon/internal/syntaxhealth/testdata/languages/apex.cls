public with sharing class Orders {
    public Integer total { get; private set; }
    public static List<Account> load(List<Account> rows, Integer limitTo) {
        Integer i = 0; Integer j = 1;
        List<Account> kept = new List<Account>();
        for (Account row : rows) {
            if (row != null && row.Name != null
                && (i < limitTo || j > 0)) {
                while (i < limitTo && j < 9) { i++; j = i > 3 ? i * 2 : -i; }
                kept.add(row);
            } else if (i == j) { break; }
        }
        for (Integer k = 0; k < 3; k++) { if (k == 1) { continue; } }
        try { update kept; } catch (DmlException e) { throw e; } finally { i = 0; }
        return [SELECT Id, Name FROM Account WHERE Name != null LIMIT 5];
    }
}
